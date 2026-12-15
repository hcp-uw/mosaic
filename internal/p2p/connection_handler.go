package p2p

/*

This file manages the liveness of the P2P network connections:
  - Leader pings STUN every 10s. Three consecutive failures → background reconnect loop.
  - All nodes (leader and members) ping each peer every 10s.
  - Any peer that hasn't ponged in 30s is evicted.
  - If an evicted peer was the leader, the member re-registers with STUN
    so STUN can elect a new leader from whoever is still active.

Members deliberately do NOT ping STUN after pairing — only the leader does.
This keeps STUN traffic minimal and reflects Mosaic's decentralized design.

*/

import (
	"fmt"
	"time"

	"github.com/hcp-uw/mosaic/internal/api"
)

const (
	peerPingInterval  = 10 * time.Second
	peerPongTimeout   = 30 * time.Second
	maxStunFailures   = 3
	stunRetryInterval = 30 * time.Second
)

// pingRoutine runs for the lifetime of the connection.
// It fires every peerPingInterval and handles both STUN keepalive (leader only)
// and peer-to-peer liveness pings (all nodes).
func (c *Client) pingRoutine() {
	ticker := time.NewTicker(peerPingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.mutex.RLock()
			state := c.state
			c.mutex.RUnlock()

			if state == StateDisconnected {
				return
			}

			c.tickStunPing(state)
			c.tickPeerPings(state)
		}
	}
}

// tickStunPing sends a STUN keepalive when appropriate:
//   - Always: while still connecting or waiting for a peer
//   - Leader only: after pairing (members stop pinging STUN once they have peers)
func (c *Client) tickStunPing(state ClientState) {
	switch state {
	case StateConnecting, StateWaiting:
		// Not yet paired — ping STUN to stay registered while waiting.
		msg := api.NewClientPingMessage(api.NewSignature(c.id))
		if err := c.sendToServer(msg); err != nil {
			c.notifyError(fmt.Errorf("STUN ping failed while waiting: %w", err))
		}

	case StateLeader:
		msg := api.NewClientPingMessage(api.NewSignature(c.id))
		if err := c.sendToServer(msg); err != nil {
			c.mutex.Lock()
			c.stunFailCount++
			failing := c.stunFailCount >= maxStunFailures
			reconnecting := c.stunReconnecting
			c.mutex.Unlock()

			if failing && !reconnecting {
				c.notifyError(fmt.Errorf("STUN unreachable after %d failures — retrying in background", maxStunFailures))
				go c.reconnectToStun()
			}
		} else {
			c.mutex.Lock()
			c.stunFailCount = 0
			c.mutex.Unlock()
		}

		// StatePaired, StateConnectedToPeer: member does not ping STUN.
	}
}

// tickPeerPings pings every peer, evicts the ones that timed out, and walks the
// fallback ladder: direct, then the UDP relay, then the TCP relay. A relay that
// hasn't carried a pong back yet gets our HandshakeInit again, and a UDP relay
// that stays unverified past relayVerifyTimeout drops to TCP
func (c *Client) tickPeerPings(state ClientState) {
	c.mutex.Lock()
	now := time.Now()
	var toSend []*PeerInfo
	deadLeaderFound := false
	var turnFallbackIDs []string     // direct timed out, try the UDP relay
	var tcpRelayFallbackIDs []string // UDP relay missing or unverified, try TCP
	var handshakeRetryIDs []string   // relayed but the session isn't up yet
	var promotionIDs []string        // relayed peers to punch toward again
	hasTURN := c.turnAddr != ""
	hasTCPRelay := c.tcpRelayAddr != ""

	for id, peer := range c.peers {
		if peer.Conn == nil {
			continue
		}
		staleness := now.Sub(peer.LastPeerPong)

		// Evict peers that haven't ponged within the full timeout window.
		if staleness > peerPongTimeout {
			if peer.IsLeader {
				deadLeaderFound = true
			}
			delete(c.peers, id)
			c.notifyError(fmt.Errorf("peer %s timed out — evicted", id))
			c.notifyPeerLeft(id)
			continue
		}

		switch {
		case !peer.ViaTURN && staleness > directTimeout:
			if hasTURN {
				turnFallbackIDs = append(turnFallbackIDs, id)
			} else if hasTCPRelay {
				tcpRelayFallbackIDs = append(tcpRelayFallbackIDs, id)
			}
		case peer.ViaTURN && peer.RelayKind == transportTURN && !peer.RelayVerified &&
			now.Sub(peer.RelayStartedAt) > relayVerifyTimeout && hasTCPRelay:
			tcpRelayFallbackIDs = append(tcpRelayFallbackIDs, id)
		case peer.ViaTURN && !peer.HandshakeDone:
			handshakeRetryIDs = append(handshakeRetryIDs, id)
		}
		if peer.ViaTURN && peer.RelayVerified {
			promotionIDs = append(promotionIDs, id)
		}

		toSend = append(toSend, peer)
	}
	c.mutex.Unlock()

	// Send pings outside the lock to avoid holding it during I/O. writeToPeer
	// encrypts once the peer's handshake is done, so an established peer's pings
	// are authenticated — a plaintext ping claiming to be that peer is rejected.
	for _, peer := range toSend {
		msg := api.NewPeerPingMessage(api.NewSignature(c.id))
		c.writeToPeer(peer, msg) //nolint:errcheck — best-effort
	}

	for _, id := range turnFallbackIDs {
		go func(peerID string) {
			if err := c.ConnectViaTURN(peerID); err != nil {
				c.notifyError(fmt.Errorf("UDP relay unavailable for %s: %w", peerID, err))
				c.fallBackToTCPRelay(peerID)
			}
		}(id)
	}
	for _, id := range tcpRelayFallbackIDs {
		go func(peerID string) {
			fmt.Printf("[P2P] %s unreachable over UDP — trying TCP relay\n", shortPeerID(peerID))
			c.fallBackToTCPRelay(peerID)
		}(id)
	}
	for _, id := range handshakeRetryIDs {
		go c.kickRelayedPeer(id)
	}
	for _, id := range promotionIDs {
		go c.tryPromoteToDirectUDP(id)
	}

	// A member whose leader just died re-registers with STUN.
	if deadLeaderFound && state != StateLeader {
		go c.reregisterWithStun()
	}
}

// reconnectToStun is started by the leader when STUN becomes unreachable.
// It retries registration every stunRetryInterval until the context is cancelled.
func (c *Client) reconnectToStun() {
	c.mutex.Lock()
	if c.stunReconnecting {
		c.mutex.Unlock()
		return
	}
	c.stunReconnecting = true
	c.mutex.Unlock()

	defer func() {
		c.mutex.Lock()
		c.stunReconnecting = false
		c.stunFailCount = 0
		c.mutex.Unlock()
	}()

	ticker := time.NewTicker(stunRetryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			if err := c.register(); err != nil {
				c.notifyError(fmt.Errorf("STUN reconnect attempt failed: %w", err))
				continue
			}
			c.notifyError(fmt.Errorf("STUN reconnected and re-registered"))
			return
		}
	}
}

// reregisterWithStun is called by a member when its leader peer dies.
// It re-registers immediately, then retries every stunRetryInterval on failure.
// STUN will either promote this node as the new leader (if it has the lowest
// queue position among remaining active clients) or pair it with the new leader.
func (c *Client) reregisterWithStun() {
	c.mutex.Lock()
	c.setState(StateWaiting)
	c.mutex.Unlock()

	// Try immediately.
	if err := c.register(); err == nil {
		return
	}

	ticker := time.NewTicker(stunRetryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			if err := c.register(); err != nil {
				c.notifyError(fmt.Errorf("STUN re-register attempt failed: %w", err))
				continue
			}
			return
		}
	}
}

// sendPeerPing sends a ping to a peer by ID.
func (c *Client) sendPeerPing(peerID string) error {
	c.mutex.RLock()
	peer := c.peers[peerID]
	c.mutex.RUnlock()

	if peer == nil || peer.Conn == nil {
		return fmt.Errorf("peer %s not connected", peerID)
	}

	// Encrypts once the handshake is done so the ping is authenticated.
	return c.writeToPeer(peer, api.NewPeerPingMessage(api.NewSignature(c.id)))
}

// sendPeerPong sends a pong response to a peer identified by their public key / ID.
func (c *Client) sendPeerPong(peerId string) error {
	c.mutex.RLock()
	peer := c.peers[peerId]
	c.mutex.RUnlock()

	if peer == nil || peer.Conn == nil {
		return fmt.Errorf("peer %s not connected", peerId)
	}

	// Encrypts once the handshake is done so the pong is authenticated.
	return c.writeToPeer(peer, api.NewPeerPongMessage(api.NewSignature(c.id)))
}
