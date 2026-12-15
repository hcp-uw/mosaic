package turn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// ClientHandlers receive what the relay delivers. Both run on the client's read goroutine
type ClientHandlers struct {
	// OnData gets a payload another peer sent us, with the sender ID the server vouches for
	OnData func(senderID string, payload []byte)
	// OnError gets server errors that concern a specific peer, such as ErrorTargetUnknown
	OnError func(code byte, peerID string)
}

// Client holds one allocation on the relay and shares it across every relayed peer
type Client struct {
	conn     *net.UDPConn
	server   *net.UDPAddr
	peerID   string
	handlers ClientHandlers

	mu          sync.Mutex
	token       [tokenSize]byte
	allocated   bool
	allocatedCh chan struct{} // closed when the current allocation is granted
	lastRefresh time.Time     // last REFRESHED from the server

	refreshInterval time.Duration
	reallocate      chan struct{} // nudges keepAlive when the server says our token is gone
	closed          chan struct{}
	closeOnce       sync.Once
	finished        sync.WaitGroup
}

// ErrNotAllocated is returned by Send while the client has no allocation
var ErrNotAllocated = errors.New("turn: no relay allocation")

// Dial opens a socket to the relay and blocks until it holds an allocation for
// peerID or ctx ends. The allocation is kept alive until Close
func Dial(ctx context.Context, serverAddress, peerID string, handlers ClientHandlers) (*Client, error) {
	if peerID == "" || len(peerID) > maxIDLength {
		return nil, fmt.Errorf("turn: invalid peer ID")
	}
	server, err := net.ResolveUDPAddr("udp", serverAddress)
	if err != nil {
		return nil, fmt.Errorf("turn: resolve %s: %w", serverAddress, err)
	}
	conn, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, fmt.Errorf("turn: open socket: %w", err)
	}
	client := &Client{
		conn:            conn,
		server:          server,
		peerID:          peerID,
		handlers:        handlers,
		allocatedCh:     make(chan struct{}),
		refreshInterval: 15 * time.Second,
		reallocate:      make(chan struct{}, 1),
		closed:          make(chan struct{}),
	}
	client.finished.Add(1)
	go client.readLoop()

	if err := client.allocate(ctx); err != nil {
		client.Close()
		return nil, err
	}
	client.finished.Add(1)
	go client.keepAlive()
	return client, nil
}

// allocate sends ALLOCATE until the server grants one. Retries cover loss of
// the ALLOCATE, the CHALLENGE or the ALLOCATED reply
func (c *Client) allocate(ctx context.Context) error {
	c.mu.Lock()
	ready := c.allocatedCh
	c.mu.Unlock()

	retry := time.NewTicker(400 * time.Millisecond)
	defer retry.Stop()
	c.send(encodeAllocate(c.peerID, nil))
	for {
		select {
		case <-ready:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("turn: allocation timed out: %w", ctx.Err())
		case <-c.closed:
			return errors.New("turn: client closed")
		case <-retry.C:
			c.send(encodeAllocate(c.peerID, nil))
		}
	}
}

// keepAlive refreshes the allocation and quietly reallocates if the server forgot us
func (c *Client) keepAlive() {
	defer c.finished.Done()
	ticker := time.NewTicker(c.refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
		case <-c.reallocate:
		}
		c.mu.Lock()
		allocated, token := c.allocated, c.token
		c.mu.Unlock()
		if allocated {
			c.send(encodeRefresh(token))
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := c.allocate(ctx); err == nil {
			fmt.Printf("[TURN] re-allocated on relay %s\n", c.server)
		}
		cancel()
	}
}

func (c *Client) send(datagram []byte) error {
	_, err := c.conn.WriteToUDP(datagram, c.server)
	return err
}

// Send relays payload to targetID
func (c *Client) Send(targetID string, payload []byte) error {
	if len(payload)+sendOverhead(targetID) > MaxDatagram {
		return fmt.Errorf("turn: payload of %d bytes is too large", len(payload))
	}
	c.mu.Lock()
	allocated, token := c.allocated, c.token
	c.mu.Unlock()
	if !allocated {
		return ErrNotAllocated
	}
	return c.send(encodeSend(token, targetID, payload))
}

// Allocated reports whether the client currently holds an allocation
func (c *Client) Allocated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.allocated
}

// LocalAddr is the client's relay socket address
func (c *Client) LocalAddr() net.Addr { return c.conn.LocalAddr() }

// Close releases the socket. The server drops the allocation once it goes idle
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.conn.Close()
	})
	c.finished.Wait()
}

func (c *Client) readLoop() {
	defer c.finished.Done()
	buffer := make([]byte, MaxDatagram+64)
	for {
		length, source, err := c.conn.ReadFromUDP(buffer)
		if err != nil {
			select {
			case <-c.closed:
				return
			default:
				continue
			}
		}
		// Only the relay server may talk to this socket
		if !source.IP.Equal(c.server.IP) || source.Port != c.server.Port {
			continue
		}
		c.handle(buffer[:length])
	}
}

func (c *Client) handle(datagram []byte) {
	op, body, err := parseFrame(datagram)
	if err != nil {
		return
	}
	switch op {
	case OpChallenge:
		if len(body) == cookieSize {
			c.send(encodeAllocate(c.peerID, body))
		}
	case OpAllocated:
		token, _, err := readToken(body)
		if err != nil {
			return
		}
		c.mu.Lock()
		c.token = token
		if !c.allocated {
			c.allocated = true
			close(c.allocatedCh)
		}
		c.lastRefresh = time.Now()
		c.mu.Unlock()
	case OpRefreshed:
		c.mu.Lock()
		c.lastRefresh = time.Now()
		c.mu.Unlock()
	case OpData:
		senderID, payload, err := readID(body)
		if err != nil || c.handlers.OnData == nil {
			return
		}
		// The read buffer is reused, so hand the handler its own copy
		owned := make([]byte, len(payload))
		copy(owned, payload)
		c.handlers.OnData(senderID, owned)
	case OpError:
		if len(body) < 1 {
			return
		}
		code := body[0]
		peerID, _, _ := readID(body[1:])
		if code == ErrorNoAllocation {
			c.mu.Lock()
			if c.allocated {
				c.allocated = false
				c.allocatedCh = make(chan struct{})
			}
			c.mu.Unlock()
			select {
			case c.reallocate <- struct{}{}:
			default:
			}
			return
		}
		if c.handlers.OnError != nil {
			c.handlers.OnError(code, peerID)
		}
	}
}
