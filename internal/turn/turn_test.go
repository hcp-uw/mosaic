package turn

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

func startTestServer(t *testing.T, configuration ServerConfig) *Server {
	t.Helper()
	server, err := NewServer("127.0.0.1:0", configuration)
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// inbox collects what a client's handlers receive
type inbox struct {
	mu     sync.Mutex
	data   []received
	errors []byte
	notify chan struct{}
}

type received struct {
	sender  string
	payload []byte
}

func newInbox() *inbox {
	return &inbox{notify: make(chan struct{}, 64)}
}

func (box *inbox) handlers() ClientHandlers {
	return ClientHandlers{
		OnData: func(sender string, payload []byte) {
			box.mu.Lock()
			box.data = append(box.data, received{sender, payload})
			box.mu.Unlock()
			box.notify <- struct{}{}
		},
		OnError: func(code byte, _ string) {
			box.mu.Lock()
			box.errors = append(box.errors, code)
			box.mu.Unlock()
			box.notify <- struct{}{}
		},
	}
}

func (box *inbox) wait(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		box.mu.Lock()
		done := condition()
		box.mu.Unlock()
		if done {
			return
		}
		select {
		case <-box.notify:
		case <-deadline:
			t.Fatal("timed out waiting for relay delivery")
		}
	}
}

func dialTest(t *testing.T, server *Server, peerID string, box *inbox) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := Dial(ctx, server.Address().String(), peerID, box.handlers())
	if err != nil {
		t.Fatalf("dial %s: %v", peerID, err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestRelay_DeliversBothWaysWithServerVouchedSender(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	aliceBox, bobBox := newInbox(), newInbox()
	alice := dialTest(t, server, "alice", aliceBox)
	bob := dialTest(t, server, "bob", bobBox)

	if err := alice.Send("bob", []byte("hello bob")); err != nil {
		t.Fatal(err)
	}
	if err := bob.Send("alice", []byte("hello alice")); err != nil {
		t.Fatal(err)
	}
	bobBox.wait(t, func() bool { return len(bobBox.data) == 1 })
	aliceBox.wait(t, func() bool { return len(aliceBox.data) == 1 })
	if bobBox.data[0].sender != "alice" || !bytes.Equal(bobBox.data[0].payload, []byte("hello bob")) {
		t.Fatalf("bob got %+v", bobBox.data[0])
	}
	if aliceBox.data[0].sender != "bob" {
		t.Fatalf("alice got sender %q", aliceBox.data[0].sender)
	}
}

func TestRelay_PreservesOrder(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	bobBox := newInbox()
	alice := dialTest(t, server, "alice", newInbox())
	dialTest(t, server, "bob", bobBox)

	const count = 50
	for index := 0; index < count; index++ {
		alice.Send("bob", []byte{byte(index)}) //nolint:errcheck
	}
	bobBox.wait(t, func() bool { return len(bobBox.data) == count })
	for index, message := range bobBox.data {
		if message.payload[0] != byte(index) {
			t.Fatalf("frame %d arrived as %d", index, message.payload[0])
		}
	}
}

func TestRelay_UnknownTargetReportsError(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	box := newInbox()
	alice := dialTest(t, server, "alice", box)
	alice.Send("nobody", []byte("x")) //nolint:errcheck
	box.wait(t, func() bool { return len(box.errors) == 1 })
	if box.errors[0] != ErrorTargetUnknown {
		t.Fatalf("expected ErrorTargetUnknown, got %d", box.errors[0])
	}
}

// Raw socket helpers for talking to the server without the client's protections
func rawSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func rawExchange(t *testing.T, conn *net.UDPConn, server *Server, datagram []byte) (byte, []byte) {
	t.Helper()
	conn.WriteToUDP(datagram, server.Address()) //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(time.Second))
	buffer := make([]byte, 2048)
	length, _, err := conn.ReadFromUDP(buffer)
	if err != nil {
		t.Fatalf("no reply: %v", err)
	}
	op, body, err := parseFrame(buffer[:length])
	if err != nil {
		t.Fatal(err)
	}
	return op, append([]byte(nil), body...)
}

// A spoofed source never sees the cookie, so it can't create an allocation
func TestRelay_AllocateNeedsCookie(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	conn := rawSocket(t)
	op, _ := rawExchange(t, conn, server, encodeAllocate("alice", nil))
	if op != OpChallenge {
		t.Fatalf("expected CHALLENGE, got %d", op)
	}
	op, _ = rawExchange(t, conn, server, encodeAllocate("alice", bytes.Repeat([]byte{7}, cookieSize)))
	if op != OpChallenge {
		t.Fatalf("forged cookie should be challenged again, got %d", op)
	}
	if server.AllocationCount() != 0 {
		t.Fatal("no allocation should exist without a valid cookie")
	}
}

// A cookie is bound to the address that asked for it
func TestRelay_CookieFromAnotherAddressRejected(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	asker, thief := rawSocket(t), rawSocket(t)
	_, cookie := rawExchange(t, asker, server, encodeAllocate("alice", nil))
	op, _ := rawExchange(t, thief, server, encodeAllocate("alice", cookie))
	if op != OpChallenge || server.AllocationCount() != 0 {
		t.Fatal("cookie must not work from a different source port")
	}
}

func TestRelay_LiveIDCannotBeTakenOver(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	dialTest(t, server, "alice", newInbox())

	attacker := rawSocket(t)
	_, cookie := rawExchange(t, attacker, server, encodeAllocate("alice", nil))
	op, body := rawExchange(t, attacker, server, encodeAllocate("alice", cookie))
	if op != OpError || body[0] != ErrorIDTaken {
		t.Fatalf("expected ErrorIDTaken, got op %d body %v", op, body)
	}
}

func TestRelay_BadTokenCannotSend(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	bobBox := newInbox()
	dialTest(t, server, "bob", bobBox)
	attacker := rawSocket(t)
	var guessed [tokenSize]byte
	op, body := rawExchange(t, attacker, server, encodeSend(guessed, "bob", []byte("spoof")))
	if op != OpError || body[0] != ErrorNoAllocation {
		t.Fatalf("expected ErrorNoAllocation, got %d", op)
	}
	time.Sleep(100 * time.Millisecond)
	bobBox.mu.Lock()
	defer bobBox.mu.Unlock()
	if len(bobBox.data) != 0 {
		t.Fatal("frame with a bad token was forwarded")
	}
}

// The token follows the client to a new address, as after a NAT rebinding
func TestRelay_TokenMovesAllocationToNewAddress(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	aliceBox := newInbox()
	dialTest(t, server, "alice", aliceBox)

	first := rawSocket(t)
	_, cookie := rawExchange(t, first, server, encodeAllocate("bob", nil))
	op, body := rawExchange(t, first, server, encodeAllocate("bob", cookie))
	if op != OpAllocated {
		t.Fatalf("expected ALLOCATED, got %d", op)
	}
	token, _, _ := readToken(body)

	rebound := rawSocket(t)
	rebound.WriteToUDP(encodeSend(token, "alice", []byte("from new port")), server.Address()) //nolint:errcheck
	aliceBox.wait(t, func() bool { return len(aliceBox.data) == 1 })
	if aliceBox.data[0].sender != "bob" {
		t.Fatalf("sender should still be bob, got %q", aliceBox.data[0].sender)
	}
}

func TestRelay_PerIPAllocationCap(t *testing.T) {
	server := startTestServer(t, ServerConfig{MaxAllocationsPerIP: 2})
	dialTest(t, server, "one", newInbox())
	dialTest(t, server, "two", newInbox())
	conn := rawSocket(t)
	_, cookie := rawExchange(t, conn, server, encodeAllocate("three", nil))
	op, body := rawExchange(t, conn, server, encodeAllocate("three", cookie))
	if op != OpError || body[0] != ErrorAllocationLimit {
		t.Fatalf("expected ErrorAllocationLimit, got %d", op)
	}
}

func TestRelay_RateLimitDropsExcess(t *testing.T) {
	server := startTestServer(t, ServerConfig{BytesPerSecond: 1, BurstBytes: 3000})
	bobBox := newInbox()
	alice := dialTest(t, server, "alice", newInbox())
	dialTest(t, server, "bob", bobBox)
	payload := bytes.Repeat([]byte{1}, 1000)
	for range 10 {
		alice.Send("bob", payload) //nolint:errcheck
	}
	time.Sleep(300 * time.Millisecond)
	bobBox.mu.Lock()
	defer bobBox.mu.Unlock()
	if len(bobBox.data) != 3 {
		t.Fatalf("expected the 3000-byte burst to pass 3 frames, got %d", len(bobBox.data))
	}
}

// After a server restart the client's token is unknown and it must reallocate on its own
func TestRelay_ClientReallocatesAfterServerRestart(t *testing.T) {
	server := startTestServer(t, ServerConfig{})
	address := server.Address().String()
	box := newInbox()
	alice := dialTest(t, server, "alice", box)
	server.Close()

	replacement, err := NewServer(address, ServerConfig{})
	if err != nil {
		t.Skipf("could not rebind %s: %v", address, err)
	}
	replacement.Start()
	t.Cleanup(replacement.Close)

	// The first send hits an unknown token and nudges the client to reallocate
	alice.Send("alice", []byte("x")) //nolint:errcheck
	deadline := time.Now().Add(3 * time.Second)
	for replacement.AllocationCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if replacement.AllocationCount() != 1 {
		t.Fatal("client did not reallocate after the server lost its state")
	}
}

func TestRelay_IdleAllocationExpires(t *testing.T) {
	server := startTestServer(t, ServerConfig{AllocationTimeout: time.Minute})
	dialTest(t, server, "alice", newInbox())
	server.mu.Lock()
	server.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	server.mu.Unlock()
	server.sweep()
	if server.AllocationCount() != 0 {
		t.Fatal("idle allocation should have been swept")
	}
}

func TestParseFrame_RejectsGarbage(t *testing.T) {
	for _, datagram := range [][]byte{nil, {'M'}, {'X', 'T', OpSend}, []byte("STUN_PUNCH")} {
		if _, _, err := parseFrame(datagram); err == nil {
			t.Errorf("accepted %q", datagram)
		}
	}
	if _, _, err := readID([]byte{5, 'a'}); err == nil {
		t.Error("accepted truncated ID")
	}
}
