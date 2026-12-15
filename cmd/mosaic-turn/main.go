// cmd/mosaic-turn runs Mosaic's UDP relay next to the STUN server. Peers that
// can't hole punch (symmetric NAT on both ends) relay through it, and peers
// without UDP at all fall back further to the TCP relay in mosaic-stun.
//
// Usage:
//
//	./mosaic-turn -public-ip 1.2.3.4 [-port 3479] [-no-rate-limit]
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/hcp-uw/mosaic/internal/turn"
)

func main() {
	publicIP := flag.String("public-ip", "", "public IP of this server, only used in log output")
	port := flag.Int("port", 3479, "UDP port to listen on")
	noRateLimit := flag.Bool("no-rate-limit", false, "lift the per-IP allocation cap for local multi-node testing")
	flag.Parse()

	if value := os.Getenv("TURN_PUBLIC_IP"); value != "" {
		*publicIP = value
	}
	if value := os.Getenv("TURN_PORT"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			*port = parsed
		}
	}
	if os.Getenv("MOSAIC_STUN_NO_RATE_LIMIT") == "1" {
		*noRateLimit = true
	}

	configuration := turn.ServerConfig{Logging: true}
	if *noRateLimit {
		configuration.MaxAllocationsPerIP = 1 << 20
		log.Println("Warning: per-IP allocation cap disabled")
	}

	address := fmt.Sprintf("0.0.0.0:%d", *port)
	server, err := turn.NewServer(address, configuration)
	if err != nil {
		log.Fatalf("failed to start relay: %v", err)
	}
	server.Start()
	fmt.Printf("Mosaic UDP relay listening on %s (public IP %q)\n", address, *publicIP)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	<-signals
	fmt.Println("\nShutting down relay...")
	server.Close()
}
