package turn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

// ServerConfig holds the relay's limits. Zero values fall back to the defaults below
type ServerConfig struct {
	// AllocationTimeout drops an allocation that has sent nothing for this long
	AllocationTimeout time.Duration
	// MaxAllocationsPerIP caps how many peer IDs one IP can hold
	MaxAllocationsPerIP int
	// BytesPerSecond and BurstBytes bound how fast one allocation can push data through the relay
	BytesPerSecond int
	BurstBytes     int
	Logging        bool
}

func (configuration *ServerConfig) withDefaults() ServerConfig {
	result := *configuration
	if result.AllocationTimeout == 0 {
		result.AllocationTimeout = 60 * time.Second
	}
	if result.MaxAllocationsPerIP == 0 {
		result.MaxAllocationsPerIP = 10
	}
	if result.BytesPerSecond == 0 {
		result.BytesPerSecond = 8 << 20
	}
	if result.BurstBytes == 0 {
		result.BurstBytes = 16 << 20
	}
	return result
}

type allocation struct {
	peerID   string
	token    [tokenSize]byte
	address  *net.UDPAddr
	lastSeen time.Time

	// Token bucket for relayed bytes
	budget     float64
	lastRefill time.Time

	// Unknown-target errors are capped so a sender can't turn the relay into an error flood
	lastErrorAt time.Time
}

// Server is the UDP relay. All packets are handled on one goroutine so frames
// between two peers keep their order
type Server struct {
	conn          *net.UDPConn
	configuration ServerConfig
	cookieSecret  [32]byte

	mu           sync.Mutex
	byPeer       map[string]*allocation
	byToken      map[[tokenSize]byte]*allocation
	countsPerIP  map[string]int
	closed       chan struct{}
	finished     sync.WaitGroup
	now          func() time.Time
	cookieWindow time.Duration
}

// NewServer listens on address (for example "0.0.0.0:3479")
func NewServer(address string, configuration ServerConfig) (*Server, error) {
	udpAddress, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return nil, fmt.Errorf("turn: resolve %s: %w", address, err)
	}
	conn, err := net.ListenUDP("udp", udpAddress)
	if err != nil {
		return nil, fmt.Errorf("turn: listen %s: %w", address, err)
	}
	server := &Server{
		conn:          conn,
		configuration: configuration.withDefaults(),
		byPeer:        make(map[string]*allocation),
		byToken:       make(map[[tokenSize]byte]*allocation),
		countsPerIP:   make(map[string]int),
		closed:        make(chan struct{}),
		now:           time.Now,
		cookieWindow:  30 * time.Second,
	}
	if _, err := rand.Read(server.cookieSecret[:]); err != nil {
		conn.Close()
		return nil, fmt.Errorf("turn: cookie secret: %w", err)
	}
	return server, nil
}

// Address returns the address the server is listening on
func (s *Server) Address() *net.UDPAddr {
	return s.conn.LocalAddr().(*net.UDPAddr)
}

// Start runs the read loop and the idle sweeper in the background
func (s *Server) Start() {
	s.finished.Add(2)
	go s.readLoop()
	go s.sweepLoop()
}

// Close stops the server and waits for its goroutines
func (s *Server) Close() {
	select {
	case <-s.closed:
		return
	default:
	}
	close(s.closed)
	s.conn.Close()
	s.finished.Wait()
}

// AllocationCount reports how many peers currently hold an allocation
func (s *Server) AllocationCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byPeer)
}

func (s *Server) logf(format string, arguments ...any) {
	if s.configuration.Logging {
		log.Printf("[TURN] "+format, arguments...)
	}
}

func (s *Server) readLoop() {
	defer s.finished.Done()
	buffer := make([]byte, MaxDatagram+64)
	for {
		length, source, err := s.conn.ReadFromUDP(buffer)
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
				continue
			}
		}
		s.handle(buffer[:length], source)
	}
}

func (s *Server) sweepLoop() {
	defer s.finished.Done()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.closed:
			return
		case <-ticker.C:
			s.sweep()
		}
	}
}

func (s *Server) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().Add(-s.configuration.AllocationTimeout)
	for _, current := range s.byPeer {
		if current.lastSeen.Before(cutoff) {
			s.removeLocked(current)
			s.logf("expired %s", shortID(current.peerID))
		}
	}
}

func (s *Server) handle(datagram []byte, source *net.UDPAddr) {
	op, body, err := parseFrame(datagram)
	if err != nil {
		return
	}
	switch op {
	case OpAllocate:
		s.handleAllocate(body, source)
	case OpRefresh:
		s.handleRefresh(body, source)
	case OpSend:
		s.handleSend(body, source)
	}
}

// cookieFor binds a challenge to the source address, the requested ID and a time window
func (s *Server) cookieFor(source *net.UDPAddr, peerID string, window int64) []byte {
	mac := hmac.New(sha256.New, s.cookieSecret[:])
	mac.Write(source.IP.To16())
	var scratch [10]byte
	binary.BigEndian.PutUint16(scratch[:2], uint16(source.Port))
	binary.BigEndian.PutUint64(scratch[2:], uint64(window))
	mac.Write(scratch[:])
	mac.Write([]byte(peerID))
	return mac.Sum(nil)[:cookieSize]
}

func (s *Server) cookieValid(source *net.UDPAddr, peerID string, cookie []byte) bool {
	window := s.now().UnixNano() / int64(s.cookieWindow)
	return hmac.Equal(cookie, s.cookieFor(source, peerID, window)) ||
		hmac.Equal(cookie, s.cookieFor(source, peerID, window-1))
}

func (s *Server) reply(destination *net.UDPAddr, datagram []byte) {
	s.conn.WriteToUDP(datagram, destination) //nolint:errcheck — UDP is best effort
}

func (s *Server) handleAllocate(body []byte, source *net.UDPAddr) {
	peerID, rest, err := readID(body)
	if err != nil || len(peerID) > maxIDLength {
		return
	}
	// Without a valid cookie the source address is unproven, so only answer with a challenge
	if len(rest) != cookieSize || !s.cookieValid(source, peerID, rest) {
		window := s.now().UnixNano() / int64(s.cookieWindow)
		s.reply(source, encodeChallenge(s.cookieFor(source, peerID, window)))
		return
	}

	s.mu.Lock()
	existing := s.byPeer[peerID]
	if existing != nil {
		if existing.address.String() == source.String() {
			// Our ALLOCATED reply was lost, so send the same token again
			existing.lastSeen = s.now()
			token := existing.token
			s.mu.Unlock()
			s.reply(source, encodeAllocated(token))
			return
		}
		s.mu.Unlock()
		s.reply(source, encodeError(ErrorIDTaken, peerID))
		return
	}
	ip := source.IP.String()
	if s.countsPerIP[ip] >= s.configuration.MaxAllocationsPerIP {
		s.mu.Unlock()
		s.reply(source, encodeError(ErrorAllocationLimit, peerID))
		return
	}
	created := &allocation{
		peerID:     peerID,
		address:    source,
		lastSeen:   s.now(),
		budget:     float64(s.configuration.BurstBytes),
		lastRefill: s.now(),
	}
	if _, err := rand.Read(created.token[:]); err != nil {
		s.mu.Unlock()
		return
	}
	s.byPeer[peerID] = created
	s.byToken[created.token] = created
	s.countsPerIP[ip]++
	s.mu.Unlock()

	s.logf("allocated %s at %s", shortID(peerID), source)
	s.reply(source, encodeAllocated(created.token))
}

// touchLocked records activity and follows the allocation to a new address after a NAT rebinding
func (s *Server) touchLocked(current *allocation, source *net.UDPAddr) {
	current.lastSeen = s.now()
	if current.address.String() == source.String() {
		return
	}
	oldIP, newIP := current.address.IP.String(), source.IP.String()
	if oldIP != newIP {
		s.decrementIPLocked(oldIP)
		s.countsPerIP[newIP]++
	}
	s.logf("%s moved %s → %s", shortID(current.peerID), current.address, source)
	current.address = source
}

func (s *Server) handleRefresh(body []byte, source *net.UDPAddr) {
	token, _, err := readToken(body)
	if err != nil {
		return
	}
	s.mu.Lock()
	current := s.byToken[token]
	if current == nil {
		s.mu.Unlock()
		s.reply(source, encodeError(ErrorNoAllocation, "?"))
		return
	}
	s.touchLocked(current, source)
	s.mu.Unlock()
	s.reply(source, encodeRefreshed())
}

func (s *Server) handleSend(body []byte, source *net.UDPAddr) {
	token, rest, err := readToken(body)
	if err != nil {
		return
	}
	targetID, payload, err := readID(rest)
	if err != nil || len(payload) == 0 {
		return
	}

	s.mu.Lock()
	sender := s.byToken[token]
	if sender == nil {
		s.mu.Unlock()
		s.reply(source, encodeError(ErrorNoAllocation, "?"))
		return
	}
	s.touchLocked(sender, source)
	if !s.spendLocked(sender, len(payload)) {
		s.mu.Unlock()
		return
	}
	target := s.byPeer[targetID]
	if target == nil {
		now := s.now()
		shouldReport := now.Sub(sender.lastErrorAt) > 500*time.Millisecond
		if shouldReport {
			sender.lastErrorAt = now
		}
		s.mu.Unlock()
		if shouldReport {
			s.reply(source, encodeError(ErrorTargetUnknown, targetID))
		}
		return
	}
	senderID := sender.peerID
	destination := target.address
	s.mu.Unlock()

	s.reply(destination, encodeData(senderID, payload))
}

// spendLocked takes size bytes from the sender's bucket, refilling it for the time since the last send
func (s *Server) spendLocked(sender *allocation, size int) bool {
	now := s.now()
	elapsed := now.Sub(sender.lastRefill).Seconds()
	sender.lastRefill = now
	sender.budget += elapsed * float64(s.configuration.BytesPerSecond)
	if limit := float64(s.configuration.BurstBytes); sender.budget > limit {
		sender.budget = limit
	}
	if sender.budget < float64(size) {
		return false
	}
	sender.budget -= float64(size)
	return true
}

func (s *Server) removeLocked(current *allocation) {
	delete(s.byPeer, current.peerID)
	delete(s.byToken, current.token)
	s.decrementIPLocked(current.address.IP.String())
}

func (s *Server) decrementIPLocked(ip string) {
	s.countsPerIP[ip]--
	if s.countsPerIP[ip] <= 0 {
		delete(s.countsPerIP, ip)
	}
}

func shortID(id string) string {
	if len(id) > 21 {
		return id[:21]
	}
	return id
}
