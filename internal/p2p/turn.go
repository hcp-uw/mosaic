package p2p

// Relay fallback, in order of preference:
//
//  1. Direct UDP with hole punching
//  2. The UDP relay (internal/turn), when punching fails but UDP works, usually symmetric NAT on both ends
//  3. The TCP relay on 443, when UDP is blocked outright
//
// Every node allocates on the UDP relay as soon as it joins, so a peer that
// relays to us always finds us there. Switching a peer onto a relay doesn't
// count as connected: RelayVerified only flips once a pong comes back over
// that relay, and a UDP relay that stays unverified for relayVerifyTimeout
// falls through to TCP. While the session isn't up we resend our HandshakeInit
// over the relay, since the copy sent direct never arrived.

import (
	"context"
	"crypto/ecdh"
	"fmt"
	"net"
	"time"

	"github.com/hcp-uw/mosaic/internal/api"
	"github.com/hcp-uw/mosaic/internal/turn"
)

// transport names the path a frame arrived on or a peer is reached through
type transport int

const (
	transportDirect transport = iota
	transportQUIC
	transportTURN
	transportTCPRelay
)

func (kind transport) String() string {
	switch kind {
	case transportTURN:
		return "UDP relay"
	case transportTCPRelay:
		return "TCP relay"
	case transportQUIC:
		return "QUIC"
	default:
		return "direct"
	}
}

// Fallback timing, vars so tests can shorten them
var (
	// directTimeout is how long a direct peer may go without a pong before we relay.
	// It fires on the 20s ping tick, a full tick before the 30s eviction
	directTimeout = 15 * time.Second

	// relayVerifyTimeout is how long a UDP relay may go unverified before falling to TCP
	relayVerifyTimeout = 8 * time.Second

	// turnAllocateTimeout bounds one attempt to get a relay allocation
	turnAllocateTimeout = 5 * time.Second

	// turnRetryInterval spaces out allocation attempts while the relay is unreachable
	turnRetryInterval = 30 * time.Second
)

// turnPacketConn routes one peer's writes through the shared relay allocation
type turnPacketConn struct {
	relay  *turn.Client
	peerID string
}

func (conn *turnPacketConn) WriteTo(data []byte, _ net.Addr) (int, error) {
	if err := conn.relay.Send(conn.peerID, data); err != nil {
		return 0, err
	}
	return len(data), nil
}

// ReadFrom is unused, relayed frames arrive through the relay client's OnData
func (conn *turnPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, fmt.Errorf("turnPacketConn: ReadFrom not supported")
}

// Close is a no-op because the allocation is shared by every relayed peer
func (conn *turnPacketConn) Close() error                       { return nil }
func (conn *turnPacketConn) LocalAddr() net.Addr                { return conn.relay.LocalAddr() }
func (conn *turnPacketConn) SetDeadline(_ time.Time) error      { return nil }
func (conn *turnPacketConn) SetReadDeadline(_ time.Time) error  { return nil }
func (conn *turnPacketConn) SetWriteDeadline(_ time.Time) error { return nil }

// startTURN keeps trying to allocate on the UDP relay until it succeeds or the client stops
func (c *Client) startTURN() {
	if c.turnAddr == "" {
		return
	}
	for {
		if _, err := c.ensureTURN(); err == nil {
			return
		} else {
			fmt.Printf("[TURN] relay %s unavailable: %v\n", c.turnAddr, err)
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(turnRetryInterval):
		}
	}
}

// ensureTURN returns the relay allocation, dialing it on first use
func (c *Client) ensureTURN() (*turn.Client, error) {
	c.turnDialMu.Lock()
	defer c.turnDialMu.Unlock()

	c.mutex.RLock()
	existing, myID := c.turnRelay, c.id
	c.mutex.RUnlock()
	if existing != nil {
		return existing, nil
	}
	if c.turnAddr == "" {
		return nil, fmt.Errorf("no UDP relay configured")
	}
	if myID == "" {
		return nil, fmt.Errorf("not registered with STUN yet")
	}

	ctx, cancel := context.WithTimeout(c.ctx, turnAllocateTimeout)
	defer cancel()
	relay, err := turn.Dial(ctx, c.turnAddr, myID, turn.ClientHandlers{
		OnData:  c.handleTURNData,
		OnError: c.handleTURNError,
	})
	if err != nil {
		return nil, err
	}
	c.mutex.Lock()
	c.turnRelay = relay
	c.mutex.Unlock()
	fmt.Printf("[TURN] allocated on relay %s as %s\n", c.turnAddr, shortPeerID(myID))
	return relay, nil
}

func (c *Client) closeTURN() {
	c.mutex.Lock()
	relay := c.turnRelay
	c.turnRelay = nil
	c.mutex.Unlock()
	if relay != nil {
		relay.Close()
	}
}

func (c *Client) handleTURNData(senderID string, payload []byte) {
	c.activateRelayForSender(senderID, transportTURN)
	c.processPeerMessage(payload, nil, transportTURN)
}

// handleTURNError drops a peer the relay can't reach straight to the TCP relay instead of waiting out the verify timeout
func (c *Client) handleTURNError(code byte, peerID string) {
	if code != turn.ErrorTargetUnknown {
		return
	}
	c.mutex.RLock()
	peer := c.peers[peerID]
	waiting := peer != nil && peer.ViaTURN && peer.RelayKind == transportTURN && !peer.RelayVerified
	c.mutex.RUnlock()
	if !waiting {
		return
	}
	fmt.Printf("[TURN] %s has no relay allocation — trying TCP relay\n", shortPeerID(peerID))
	go c.fallBackToTCPRelay(peerID)
}

func (c *Client) fallBackToTCPRelay(peerID string) {
	if c.tcpRelayAddr == "" {
		return
	}
	if err := c.ConnectViaTCPRelay(peerID); err != nil {
		c.notifyError(fmt.Errorf("TCP relay fallback failed for %s: %w", peerID, err))
	}
}

// ConnectViaTURN moves peerID onto the UDP relay and starts the handshake over it
func (c *Client) ConnectViaTURN(peerID string) error {
	relay, err := c.ensureTURN()
	if err != nil {
		return err
	}
	if !c.switchPeerToRelay(peerID, &turnPacketConn{relay: relay, peerID: peerID}, transportTURN) {
		return nil
	}
	fmt.Printf("[TURN] direct path to %s timed out — relaying via %s\n", shortPeerID(peerID), c.turnAddr)
	c.kickRelayedPeer(peerID)
	return nil
}

// switchPeerToRelay points the peer at conn. It reports false when the peer is
// gone or already on this relay
func (c *Client) switchPeerToRelay(peerID string, conn net.PacketConn, kind transport) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	peer := c.peers[peerID]
	if peer == nil || (peer.ViaTURN && peer.RelayKind == kind) {
		return false
	}
	peer.Conn = conn
	peer.ViaTURN = true
	peer.RelayKind = kind
	peer.RelayStartedAt = time.Now()
	peer.RelayVerified = false
	// Give the relay a fresh eviction window
	peer.LastPeerPong = time.Now()
	return true
}

// activateRelayForSender sends our replies back the way a relayed frame came.
// A UDP relay frame upgrades a peer that was on TCP, but TCP never downgrades a working UDP relay
func (c *Client) activateRelayForSender(senderID string, kind transport) {
	c.mutex.RLock()
	peer := c.peers[senderID]
	turnRelay, tcpRelay := c.turnRelay, c.tcpRelay
	c.mutex.RUnlock()
	if peer == nil {
		return
	}

	var conn net.PacketConn
	switch kind {
	case transportTURN:
		if turnRelay == nil {
			return
		}
		conn = &turnPacketConn{relay: turnRelay, peerID: senderID}
	case transportTCPRelay:
		if tcpRelay == nil {
			return
		}
		c.mutex.RLock()
		alreadyRelayed := peer.ViaTURN
		c.mutex.RUnlock()
		if alreadyRelayed {
			return
		}
		conn = &tcpRelayPacketConn{relay: tcpRelay, peerID: senderID}
	default:
		return
	}
	if c.switchPeerToRelay(senderID, conn, kind) {
		fmt.Printf("[%s] %s reached us over the relay — replying the same way\n", kind, shortPeerID(senderID))
		c.kickRelayedPeer(senderID)
	}
}

// kickRelayedPeer sends our HandshakeInit (if the session isn't up yet) and a ping over the peer's current path
func (c *Client) kickRelayedPeer(peerID string) {
	c.mutex.RLock()
	peer := c.peers[peerID]
	var ephemeralKey []byte
	if peer != nil && !peer.HandshakeDone && len(peer.EphemeralPrivKey) > 0 {
		ephemeralKey = append([]byte(nil), peer.EphemeralPrivKey...)
	}
	c.mutex.RUnlock()
	if peer == nil {
		return
	}
	if ephemeralKey != nil {
		c.sendHandshakeInit(peer, ephemeralKey)
	}
	c.sendPeerPing(peerID) //nolint:errcheck — best effort, the next tick pings again
}

// sendHandshakeInit sends our signed HandshakeInit in the clear over the peer's current Conn
func (c *Client) sendHandshakeInit(peer *PeerInfo, ephemeralKey []byte) {
	privateKey, err := ecdh.X25519().NewPrivateKey(ephemeralKey)
	if err != nil {
		return
	}
	data, err := c.buildHandshakeInit(privateKey.PublicKey().Bytes()).Serialize()
	if err != nil {
		return
	}
	c.mutex.RLock()
	conn, address := peer.Conn, peer.Address
	c.mutex.RUnlock()
	if conn != nil {
		conn.WriteTo(data, address) //nolint:errcheck — best effort, resent every tick until the session is up
	}
}

// tryPromoteToDirectUDP sends an encrypted ping straight to a relayed peer. If
// the NAT now lets it through, the peer answers on its direct socket and the
// PeerPong handler moves the peer back off the relay. Only peers with a session
// qualify, so a spoofed plaintext pong can't pull anyone off the relay
func (c *Client) tryPromoteToDirectUDP(peerID string) {
	c.mutex.RLock()
	peer := c.peers[peerID]
	serverConn, myID := c.serverConn, c.id
	var address *net.UDPAddr
	ready := false
	if peer != nil {
		address = peer.Address
		ready = peer.ViaTURN && peer.HandshakeDone
	}
	c.mutex.RUnlock()
	if !ready || serverConn == nil || address == nil {
		return
	}
	data, err := api.NewPeerPingMessage(api.NewSignature(myID)).Serialize()
	if err != nil {
		return
	}
	sealed, err := peer.sealForPeer(data)
	if err != nil {
		return
	}
	for range 2 {
		serverConn.WriteToUDP(sealed, address) //nolint:errcheck — best effort
		time.Sleep(100 * time.Millisecond)
	}
}

// sendDirectPong answers a direct ping from a relayed peer on the direct socket
func (c *Client) sendDirectPong(peerID string, address *net.UDPAddr) error {
	c.mutex.RLock()
	peer := c.peers[peerID]
	serverConn, myID := c.serverConn, c.id
	c.mutex.RUnlock()
	if peer == nil || serverConn == nil || !peer.HandshakeDone {
		return fmt.Errorf("no session with %s", peerID)
	}
	data, err := api.NewPeerPongMessage(api.NewSignature(myID)).Serialize()
	if err != nil {
		return err
	}
	sealed, err := peer.sealForPeer(data)
	if err != nil {
		return err
	}
	_, err = serverConn.WriteToUDP(sealed, address)
	return err
}

func shortPeerID(id string) string {
	if len(id) > 21 {
		return id[:21]
	}
	return id
}

// minPeerIDLen returns min(8, len(id)) for log truncation
func minPeerIDLen(id string) int {
	return min(8, len(id))
}

// PeerPath reports how peerID is reached ("direct", "UDP relay" or "TCP relay"),
// whether that path has carried a pong back, and whether the session is up
func (c *Client) PeerPath(peerID string) (path string, verified bool, handshakeDone bool) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	peer := c.peers[peerID]
	if peer == nil {
		return "", false, false
	}
	if !peer.ViaTURN {
		return transportDirect.String(), true, peer.HandshakeDone
	}
	return peer.RelayKind.String(), peer.RelayVerified, peer.HandshakeDone
}
