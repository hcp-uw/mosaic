// natpeer drives the NAT simulation in test/natsim. It has three modes:
//
//	echo   runs on the public server and reports the source address it sees
//	probe  runs behind a NAT and checks that the NAT is really symmetric
//	peer   joins the network through a real p2p.Client and reports the path it ends up on
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hcp-uw/mosaic/internal/api"
	"github.com/hcp-uw/mosaic/internal/p2p"
)

func main() {
	mode := flag.String("mode", "peer", "echo, probe or peer")
	echoPorts := flag.String("echo-ports", "5000,5001", "echo: ports to listen on")
	echoHost := flag.String("echo-host", "", "probe: echo server IP")
	stunAddress := flag.String("stun", "", "peer: STUN server host:port")
	turnAddress := flag.String("turn", "", "peer: UDP relay host:port, empty disables it")
	tcpRelayAddress := flag.String("tcp-relay", "", "peer: TCP relay host:port, empty disables it")
	name := flag.String("name", "peer", "peer: name used in output")
	expectPath := flag.String("expect-path", "", "peer: path the test requires, for example \"UDP relay\"")
	burst := flag.Int("burst", 200, "peer: number of 1 KB messages to send once connected")
	timeout := flag.Duration("timeout", 120*time.Second, "peer: give up after this long")
	settle := flag.Duration("settle", 45*time.Second, "peer: how long to wait for the expected path after the burst")
	flag.Parse()

	switch *mode {
	case "echo":
		runEcho(strings.Split(*echoPorts, ","))
	case "probe":
		os.Exit(runProbe(*echoHost, strings.Split(*echoPorts, ",")))
	case "peer":
		os.Exit(runPeer(*name, *stunAddress, *turnAddress, *tcpRelayAddress, *expectPath, *burst, *timeout, *settle))
	default:
		fmt.Fprintln(os.Stderr, "unknown mode", *mode)
		os.Exit(2)
	}
}

// runEcho answers "map" with the source it saw. "cross" makes the NEXT port answer
// instead, which a NAT with address-and-port filtering must drop
func runEcho(ports []string) {
	conns := make([]*net.UDPConn, len(ports))
	for index, port := range ports {
		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: atoi(port)})
		if err != nil {
			panic(err)
		}
		conns[index] = conn
	}
	fmt.Println("NATTEST echo listening on", ports)
	var waitGroup sync.WaitGroup
	for index, conn := range conns {
		waitGroup.Add(1)
		go func(index int, conn *net.UDPConn) {
			defer waitGroup.Done()
			buffer := make([]byte, 1500)
			for {
				length, source, err := conn.ReadFromUDP(buffer)
				if err != nil {
					return
				}
				request := string(buffer[:length])
				reply := []byte("seen " + source.String())
				if request == "cross" {
					conns[(index+1)%len(conns)].WriteToUDP([]byte("crossed"), source) //nolint:errcheck
					continue
				}
				conn.WriteToUDP(reply, source) //nolint:errcheck
			}
		}(index, conn)
	}
	waitGroup.Wait()
}

func runProbe(host string, ports []string) int {
	conn, err := net.ListenUDP("udp", nil)
	if err != nil {
		panic(err)
	}
	defer conn.Close()
	buffer := make([]byte, 1500)
	ask := func(port string, request string) (string, error) {
		target := &net.UDPAddr{IP: net.ParseIP(host), Port: atoi(port)}
		conn.WriteToUDP([]byte(request), target) //nolint:errcheck
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		length, _, err := conn.ReadFromUDP(buffer)
		if err != nil {
			return "", err
		}
		return string(buffer[:length]), nil
	}

	first, err := ask(ports[0], "map")
	if err != nil {
		fmt.Println("NATTEST probe: no reply from echo server:", err)
		return 1
	}
	second, err := ask(ports[1], "map")
	if err != nil {
		fmt.Println("NATTEST probe: no reply from second echo port:", err)
		return 1
	}
	crossed, crossErr := ask(ports[0], "cross")

	mappingDependsOnDestination := first != second
	filteringDropsOtherPorts := crossErr != nil
	fmt.Printf("NATTEST probe local=%s\n", conn.LocalAddr())
	fmt.Printf("NATTEST probe mapping toward :%s → %s\n", ports[0], strings.TrimPrefix(first, "seen "))
	fmt.Printf("NATTEST probe mapping toward :%s → %s\n", ports[1], strings.TrimPrefix(second, "seen "))
	fmt.Printf("NATTEST probe endpoint-dependent mapping=%v\n", mappingDependsOnDestination)
	if filteringDropsOtherPorts {
		fmt.Println("NATTEST probe reply from an uncontacted port was dropped (address+port dependent filtering)")
	} else {
		fmt.Printf("NATTEST probe reply from an uncontacted port got through: %q\n", crossed)
	}
	if mappingDependsOnDestination && filteringDropsOtherPorts {
		fmt.Println("NATTEST probe verdict=symmetric")
	} else {
		fmt.Println("NATTEST probe verdict=not-symmetric")
	}
	return 0
}

type peerResult struct {
	mu         sync.Mutex
	received   int
	firstAt    time.Time
	lastAt     time.Time
	peerFinish bool
	afterMove  int
}

func runPeer(name, stunAddress, turnAddress, tcpRelayAddress, expectPath string, burst int, timeout, settle time.Duration) int {
	started := time.Now()
	logf := func(format string, arguments ...any) {
		fmt.Printf("NATTEST %s +%.1fs "+format+"\n", append([]any{name, time.Since(started).Seconds()}, arguments...)...)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	publicKeyDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		panic(err)
	}
	configuration := p2p.DefaultClientConfig(stunAddress, turnAddress)
	configuration.TCPRelayAddress = tcpRelayAddress
	configuration.NodeID = name
	configuration.AccountPrivKey = key
	configuration.AccountPubKeyDER = publicKeyDER
	client, err := p2p.NewClient(configuration)
	if err != nil {
		panic(err)
	}

	result := &peerResult{}
	handshakes := make(chan string, 8)
	client.OnPeerAssigned(func(peer *p2p.PeerInfo) {
		logf("assigned peer %s", peer.ID)
		if err := client.ConnectToPeer(peer); err != nil {
			logf("connect error: %v", err)
		}
	})
	client.OnHandshakeDone(func(peerID string) { handshakes <- peerID })
	client.OnMessageReceived(func(data []byte) {
		message, err := api.DeserializeMessage(data)
		if err != nil || message.Type != api.PeerTextMessage {
			return
		}
		text, err := message.GetPeerTextMessageData()
		if err != nil {
			return
		}
		result.mu.Lock()
		defer result.mu.Unlock()
		if strings.HasPrefix(text.Message, "done") {
			result.peerFinish = true
			return
		}
		if strings.HasPrefix(text.Message, "after-move") {
			result.afterMove++
			return
		}
		if result.received == 0 {
			result.firstAt = time.Now()
		}
		result.received++
		result.lastAt = time.Now()
	})

	if err := client.ConnectToStun(); err != nil {
		logf("STUN failed: %v", err)
		return 1
	}
	logf("registered as %s", client.GetID())

	var peerID string
	select {
	case peerID = <-handshakes:
	case <-time.After(timeout):
		logf("FAIL no session within %s", timeout)
		for _, peer := range client.GetConnectedPeers() {
			path, verified, handshakeDone := client.PeerPath(peer.ID)
			logf("peer %s path=%q verified=%v handshake=%v", peer.ID, path, verified, handshakeDone)
		}
		return 1
	}
	handshakeAt := time.Since(started)
	sessionPath, sessionVerified, _ := client.PeerPath(peerID)
	logf("session up with %s over %q (verified=%v)", peerID, sessionPath, sessionVerified)

	// A short pause lets the other side finish its half of the handshake before the burst
	time.Sleep(2 * time.Second)
	padding := strings.Repeat("x", 1000)
	sendStarted := time.Now()
	sent := 0
	for index := 0; index < burst; index++ {
		message := api.NewPeerTextMessage(fmt.Sprintf("burst %s %d %s", name, index, padding), client.GetID())
		if client.SendToPeer(peerID, message) == nil {
			sent++
		}
		time.Sleep(2 * time.Millisecond)
	}
	sendElapsed := time.Since(sendStarted)
	// Snapshot the path now, before either side starts leaving. If we're not on the
	// expected path yet, give promotion (relay → direct) a chance to happen
	path, verified, handshakeDone := client.PeerPath(peerID)
	settleDeadline := time.Now().Add(settle)
	for expectPath != "" && path != expectPath && time.Now().Before(settleDeadline) {
		time.Sleep(500 * time.Millisecond)
		path, verified, handshakeDone = client.PeerPath(peerID)
	}
	if path != sessionPath {
		logf("path moved from %q to %q", sessionPath, path)
		// Prove the new path carries traffic too
		for index := 0; index < 20; index++ {
			client.SendToPeer(peerID, api.NewPeerTextMessage(fmt.Sprintf("after-move %s %d", name, index), client.GetID())) //nolint:errcheck
			time.Sleep(5 * time.Millisecond)
		}
	}
	for range 5 {
		client.SendToPeer(peerID, api.NewPeerTextMessage("done "+name, client.GetID())) //nolint:errcheck
		time.Sleep(200 * time.Millisecond)
	}

	deadline := time.Now().Add(settle + 20*time.Second)
	for time.Now().Before(deadline) {
		result.mu.Lock()
		finished := result.peerFinish
		result.mu.Unlock()
		if finished {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Keep answering pings briefly so the other side can finish its burst too
	time.Sleep(3 * time.Second)

	result.mu.Lock()
	received := result.received
	afterMove := result.afterMove
	window := result.lastAt.Sub(result.firstAt)
	result.mu.Unlock()
	throughput := 0.0
	if window > 0 {
		throughput = float64(received) * 1000 / window.Seconds() / 1024
	}
	fmt.Printf("NATTEST RESULT name=%s path=%q verified=%v handshake=%v session_at=%.1fs sent=%d send_time=%.2fs received=%d/%d receive_rate=%.0fKB/s after_move_received=%d\n",
		name, path, verified, handshakeDone, handshakeAt.Seconds(), sent, sendElapsed.Seconds(), received, burst, throughput, afterMove)
	client.DisconnectFromStun() //nolint:errcheck

	if !handshakeDone || !verified || received == 0 {
		fmt.Printf("NATTEST FAIL %s: no traffic over the session\n", name)
		return 1
	}
	if expectPath != "" && path != expectPath {
		fmt.Printf("NATTEST FAIL %s: expected path %q, got %q\n", name, expectPath, path)
		return 1
	}
	fmt.Printf("NATTEST PASS %s\n", name)
	return 0
}

func atoi(text string) int {
	var value int
	fmt.Sscanf(strings.TrimSpace(text), "%d", &value) //nolint:errcheck
	return value
}
