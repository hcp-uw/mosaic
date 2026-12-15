package handlers

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hcp-uw/mosaic/internal/api"
	"github.com/hcp-uw/mosaic/internal/cli/protocol"
	"github.com/hcp-uw/mosaic/internal/cli/shared"
	"github.com/hcp-uw/mosaic/internal/daemon/handlers/helpers"
	filesystem "github.com/hcp-uw/mosaic/internal/fileSystem"
	"github.com/hcp-uw/mosaic/internal/p2p"
	"github.com/hcp-uw/mosaic/internal/transfer"
)

// manifestSyncMu serialises concurrent handleManifestSync calls so that
// parallel incoming syncs don't produce inconsistent views of the manifest
// and spuriously remove files that are present in the merged result.
var manifestSyncMu sync.Mutex

// joinSync holds the state used by GetJoinSyncStatus and IsJoinSettling.
// All fields are accessed atomically via their own methods.
var joinSync struct {
	manifestSynced atomic.Bool
	joinTimeNano   atomic.Int64 // Unix nanosecond when join started; 0 = not joined
	busy           atomic.Bool  // true while settling after join
}

// resetJoinSyncState resets join-sync state and transfer-layer counters for a fresh join.
func resetJoinSyncState() {
	joinSync.manifestSynced.Store(false)
	joinSync.joinTimeNano.Store(time.Now().UnixNano())
	joinSync.busy.Store(true)
	transfer.ResetJoinSync()
}

func markManifestSynced() {
	joinSync.manifestSynced.Store(true)
}

// IsJoinSettling returns true while the post-join manifest and shard sync is
// still in progress. Upload operations should refuse while this is true.
func IsJoinSettling() bool {
	return joinSync.busy.Load()
}

// GetJoinSyncStatus returns the current sync progress for the /join-sync-status
// HTTP endpoint. settled is true once the node is ready to use.
func GetJoinSyncStatus() (settled, manifestSynced bool, shardsReceived int, elapsedMs int64) {
	manifestSynced = joinSync.manifestSynced.Load()
	joinedNano := joinSync.joinTimeNano.Load()
	if joinedNano > 0 {
		elapsedMs = (time.Now().UnixNano() - joinedNano) / 1e6
	}
	shardsReceived, lastActivityNano := transfer.GetJoinShardActivity()

	if !joinSync.busy.Load() {
		settled = true
		return
	}

	switch {
	case !manifestSynced:
		// No peer seen yet — settle after 6 s (solo node or slow peer).
		settled = elapsedMs > 6000
	case lastActivityNano == 0:
		// Manifest synced but no shards arrived — settle after 2 s.
		settled = elapsedMs > 2000
	default:
		// Shards are coming in — settle 2 s after the last one.
		settled = (time.Now().UnixNano()-lastActivityNano)/1e6 > 2000
	}

	if settled {
		joinSync.busy.Store(false)
	}
	return
}

// HandleJoin joins the P2P network, verifying the STUN connection before returning.
func HandleJoin(req protocol.JoinRequest) protocol.JoinResponse {
	fmt.Println("Daemon: joining network.")

	errCh := make(chan error, 1)
	go runClient(req.ServerAddress, errCh)

	if err := <-errCh; err != nil {
		return protocol.JoinResponse{Success: false, Details: err.Error()}
	}

	return protocol.JoinResponse{Success: true, Details: "Joined network successfully."}
}

func runClient(serverAddr string, errCh chan<- error) {
	mosaicDir := shared.MosaicDir()
	resetJoinSyncState()

	// The account key signs the handshake so peers can verify which account this
	// session belongs to. It only exists after login, so joining requires being
	// logged in — an anonymous (unsigned) peer would let a man-in-the-middle strip
	// the signature and impersonate, defeating the whole point.
	kp, kpErr := filesystem.LoadOrCreateUserKey(shared.UserKeyPath())
	if kpErr != nil {
		errCh <- fmt.Errorf("must be logged in to join the network (run 'mos login <key>'): %w", kpErr)
		return
	}
	accountPubDER, pderr := filesystem.PublicKeyBytes(kp.Public)
	if pderr != nil {
		errCh <- fmt.Errorf("could not encode account public key: %w", pderr)
		return
	}

	config := p2p.DefaultClientConfig(serverAddr, relayAddress("MOSAIC_TURN_SERVER", shared.DefaultTURNServer))
	config.TCPRelayAddress = relayAddress("MOSAIC_TCP_RELAY_SERVER", shared.DefaultTCPRelayServer)
	config.NodeID = loadOrCreateStunNodeID()
	config.AccountPrivKey = kp.Private
	config.AccountPubKeyDER = accountPubDER
	client, err := p2p.NewClient(config)
	if err != nil {
		log.Printf("Failed to create P2P client: %v", err)
		errCh <- err
		return
	}

	// Expose the client so upload/broadcast handlers can reach it.
	SetP2PClient(client)

	// Start the shared send rate-limiter used by UploadFile.
	transfer.Init(context.Background())

	// Register the shard-stored callback so the manifest is updated and
	// broadcast each time this node stores a new shard (upload or receive).
	transfer.SetShardStoredCallback(func(contentHash string, shardIndex int) {
		recordShardInManifest(client, contentHash, shardIndex)
	})

	// Register the shard-sent callback so we record the peer as a holder
	// immediately after sending, without waiting for the peer's assembly.
	transfer.SetShardSentCallback(func(contentHash string, shardIndex int, peerID string) {
		recordShardHolderForPeer(client, contentHash, shardIndex, peerID)
	})

	// Register QUIC shard-stream handlers.
	//
	// quicBinaryFrameHandler is called SYNCHRONOUSLY from the QUIC stream-reader
	// goroutine so the assembly map is fully populated before the stream-done
	// notification fires (preventing the race where ShardStreamAck reported chunks
	// missing because they hadn't been stored yet).
	//
	// quicStreamDoneFn fires (in a goroutine) on stream EOF and sends ShardStreamAck
	// directly — replacing the UDP ShardStreamDone / race-condition path.
	client.SetQUICBinaryFrameHandler(func(_ string, data []byte) {
		defer recoverPanic("quicBinaryFrame")
		transfer.HandleBinaryShardChunk(data)
	})
	client.SetQUICStreamDoneCallback(func(senderID string, lastFrame []byte) {
		defer recoverPanic("quicStreamDone")
		transfer.HandleQUICStreamDone(senderID, lastFrame, client)
	})

	// Wire shard-probe handlers (transfer imports p2p so we register callbacks
	// here to break the import cycle).
	client.SetShardProbeHandler(func(msg *api.Message) {
		transfer.HandleShardProbe(msg, client)
	})
	client.SetShardProbeAckHandler(func(msg *api.Message) {
		transfer.HandleShardProbeAck(msg)
	})

	// Register the shard-relay callback so that when a shard arrives via a
	// one-hop relay (another peer streamed it to us on behalf of a requester who
	// couldn't reach the holder directly), we forward it to the original requester.
	transfer.SetShardRelayCallback(func(fileHash string, shardIndex int, requesterIDs []string) {
		meta := transfer.FindShardMetaByHash(fileHash)
		if meta == nil {
			return
		}
		for _, requesterID := range requesterIDs {
			go transfer.StreamShardToPeer(fileHash, meta, shardIndex, requesterID, client)
		}
	})

	client.OnStateChange(func(state p2p.ClientState) {
		fmt.Printf("[P2P] State: %s\n", state)
	})

	client.OnPeerAssigned(func(peer *p2p.PeerInfo) {
		fmt.Printf("[P2P] Peer assigned: %s (%s)\n", peer.ID, peer.Address)
		if err := client.ConnectToPeer(peer); err != nil {
			fmt.Printf("[P2P] Failed to connect to peer: %v\n", err)
			return
		}
		fmt.Printf("[P2P] Connected to peer %s\n", peer.ID)
		go announceIdentity(client)
	})

	// Wait until the session handshake is complete before sending anything that
	// requires encryption or an ack. Pre-handshake, Droplet's HandshakeDone may
	// flip mid-transfer causing some shard chunks to be AES-encrypted while
	// Mac's session key isn't set yet — those chunks are silently dropped on
	// the receiver side. The QUIC dial also starts only after handshake, so
	// redistribution pre-handshake always falls back to unreliable UDP with
	// half the chunks potentially discarded.
	client.OnHandshakeDone(func(peerID string) {
		fmt.Printf("[P2P] Handshake done with %s — pushing manifest and redistributing shards\n", peerID)
		go pushManifestToPeer(mosaicDir, client, peerID)
		go SyncUserStubs()
		go redistributeShardsToNewPeer(peerID, client)
	})

	client.OnPeerLeft(func(peerID string) {
		fmt.Printf("[P2P] Peer left: %s\n", peerID)
		forgetManifestPeer(peerID) // reset delta-sync state so a reconnect gets a full sync
		go handlePeerLeft(peerID, mosaicDir, client)
	})

	client.OnError(func(err error) {
		fmt.Printf("[P2P] Error: %v\n", err)
	})

	client.OnMessageReceived(func(data []byte) {
		// Binary shard frame — skip JSON parsing entirely. Every handler runs via
		// safeGo (or defer recoverPanic) so a malformed message from an untrusted
		// peer can only fail that one message, never crash the daemon.
		if len(data) > 0 && data[0] == 0x01 {
			safeGo("binaryShardChunk", func() { transfer.HandleBinaryShardChunk(data) })
			return
		}
		msg, err := api.DeserializeMessage(data)
		if err != nil {
			return
		}
		switch msg.Type {
		case api.PeerTextMessage:
			d, err := msg.GetPeerTextMessageData()
			if err == nil {
				fmt.Printf("[DEBUG] received from %s: %q\n", msg.Sign.PubKey, d.Message)
			}
		case api.ManifestSync:
			safeGo("manifestSync", func() { handleManifestSync(mosaicDir, msg) })
		case api.ShardRequest:
			safeGo("shardRequest", func() { transfer.HandleShardRequest(msg, client) })
		case api.ShardStreamDone:
			safeGo("shardStreamDone", func() { transfer.HandleShardStreamDone(msg, client) })
		case api.ShardStreamAck:
			safeGo("shardStreamAck", func() { transfer.HandleShardStreamAck(msg, client) })
		case api.ShardResponse:
			safeGo("shardResponse", func() { handleShardResponse(msg) })
		case api.IdentityAnnounce:
			// nothing to store — pubkey is in msg.Sign.PubKey, used passively
		case api.IdentityChallenge:
			safeGo("identityChallenge", func() { handleIdentityChallenge(msg, client) })
		case api.IdentityResponse:
			safeGo("identityResponse", func() { DeliverChallengeResponse(msg) })
		case api.ShardDelete:
			safeGo("shardDelete", func() { handleShardDelete(msg) })
		}
	})

	fmt.Printf("[P2P] Connecting to STUN server at %s…\n", serverAddr)
	if err := client.ConnectToStun(); err != nil {
		log.Printf("Failed to connect to STUN: %v", err)
		SetP2PClient(nil)
		errCh <- err
		return
	}
	errCh <- nil
	fmt.Println("[P2P] Connected. Waiting for peers.")

	// Activate the storage-proof audit: periodically challenge peers to prove
	// they still hold the shards they claim, evicting any that repeatedly fail.
	go startStorageAudit(client)

	// Full-sync backstop: manifest broadcasts are deltas (only newer records), so
	// a periodic full sync heals any delta lost over UDP.
	go startManifestFullSync(client)
}

// relayAddress lets an env var point a relay at a test server, "off" disables it
func relayAddress(environmentVariable, fallback string) string {
	value := strings.TrimSpace(os.Getenv(environmentVariable))
	switch value {
	case "":
		return fallback
	case "off":
		return ""
	default:
		return value
	}
}

// loadOrCreateStunNodeID returns a stable per-machine identifier used by the STUN
// server to restore this node's queue position after a server restart. It is a
// random 16-byte hex string persisted at ~/.mosaic-stun-id, generated on first
// use. On any I/O error it returns "" so registration falls back to the old
// stateless behaviour rather than failing.
func loadOrCreateStunNodeID() string {
	path := shared.StunNodeIDPath()
	if data, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	id := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(id), 0600); err != nil {
		fmt.Printf("[P2P] could not persist STUN node ID: %v\n", err)
	}
	return id
}

// pushManifestToPeer sends our local network manifest to a newly connected peer.
// Retries until a peer is reachable (ConnectToPeer is async so Conn may not be
// set yet when OnPeerAssigned fires). This is a FULL sync (first contact), which
// also seeds the delta-sync state so subsequent broadcasts to this peer are deltas.
func pushManifestToPeer(mosaicDir string, client *p2p.Client, peerID string) {
	aesKey, err := filesystem.LoadOrCreateNetworkKey(shared.NetworkKeyPath())
	if err != nil {
		fmt.Println("pushManifestToPeer: could not load network key:", err)
		return
	}
	m, err := filesystem.ReadNetworkManifest(mosaicDir, aesKey)
	if err != nil {
		fmt.Println("pushManifestToPeer: could not read manifest:", err)
		return
	}
	data, err := filesystem.ManifestToJSON(m)
	if err != nil {
		fmt.Println("pushManifestToPeer: could not serialize manifest:", err)
		return
	}

	msg := api.NewManifestSyncMessage(client.GetID(), data)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := client.SendReliableToPeer(peerID, msg); err == nil {
			noteManifestSent(peerID, m)
			fmt.Printf("pushManifestToPeer: full manifest pushed to %s\n", peerID)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Printf("pushManifestToPeer: timed out sending to %s\n", peerID)
}

// handleManifestSync merges a received manifest into our local one.
func handleManifestSync(mosaicDir string, msg *api.Message) {
	manifestSyncMu.Lock()
	defer manifestSyncMu.Unlock()

	syncData, err := msg.GetManifestSyncData()
	if err != nil {
		fmt.Println("handleManifestSync: could not parse message:", err)
		return
	}
	remote, err := filesystem.ManifestFromJSON(syncData.ManifestJSON)
	if err != nil {
		fmt.Println("handleManifestSync: could not parse remote manifest:", err)
		return
	}
	aesKey, err := filesystem.LoadOrCreateNetworkKey(shared.NetworkKeyPath())
	if err != nil {
		fmt.Println("handleManifestSync: could not load network key:", err)
		return
	}

	merged, changed, err := filesystem.MergeAndWriteNetworkManifest(mosaicDir, aesKey, remote)
	if err != nil {
		fmt.Println("handleManifestSync: could not merge/write manifest:", err)
		return
	}
	markManifestSynced()

	// The sender demonstrably holds the records it just sent us, so record that so
	// we never delta them back — and so a later broadcast to it skips them.
	noteManifestReceived(msg.Sign.PubKey, remote)

	// If the merge brought in new information, forward the combined result to
	// all OTHER peers. Exclude the sender to prevent an infinite ping-pong
	// where both nodes keep bouncing the manifest back and forth.
	if changed {
		senderID := msg.Sign.PubKey
		go BroadcastNetworkManifestExcluding(merged, senderID)
	}

	// Replay our chain and sync local state with the network manifest.
	// Load the user's key so GetUserFiles can decrypt file names — without it
	// the function returns entries with empty Name fields and every local file
	// would appear "deleted" and be removed from local state.
	accountID := helpers.GetAccountID()
	if !filesystem.UserExistsInNetwork(merged, accountID) {
		return // no files for this user yet
	}
	var chainMetaKey *[32]byte
	if kp, kpErr := filesystem.LoadOrCreateUserKey(shared.UserKeyPath()); kpErr == nil {
		k := filesystem.MetaKeyFromKP(kp)
		chainMetaKey = &k
	}
	files := filesystem.GetUserFiles(merged, accountID, chainMetaKey)

	// Build a set of currently-live names so we can detect deletions.
	networkNames := make(map[string]bool, len(files))
	for _, f := range files {
		networkNames[f.Name] = true
	}

	// Remove local entries for files that no longer exist in the network manifest.
	localEntries, lerr := filesystem.ReadManifest(mosaicDir)
	if lerr == nil {
		for name, entry := range localEntries {
			if !networkNames[name] {
				if err := filesystem.RemoveFromManifest(mosaicDir, name); err != nil {
					fmt.Printf("handleManifestSync: could not remove %s from local manifest: %v\n", name, err)
				}
				if err := filesystem.RemoveStub(mosaicDir, name); err != nil && !os.IsNotExist(err) {
					fmt.Printf("handleManifestSync: could not remove stub for %s: %v\n", name, err)
				}
				if entry.ContentHash != "" {
					transfer.DeleteLocalShards(entry.ContentHash)
				}
				fmt.Printf("handleManifestSync: removed deleted file %s from local state\n", name)
			}
		}
	}

	// Add stubs for files we don't have locally yet.
	var added []string
	for _, f := range files {
		if !filesystem.IsSafeFileName(f.Name) || filesystem.IsInManifest(mosaicDir, f.Name) {
			continue
		}
		if err := filesystem.AddToManifest(mosaicDir, f.Name, f.Size, accountID, f.ContentHash); err != nil {
			fmt.Printf("handleManifestSync: could not add %s to manifest: %v\n", f.Name, err)
			continue
		}
		if err := filesystem.WriteStub(mosaicDir, f.Name, f.Size, accountID, f.ContentHash); err != nil {
			fmt.Printf("handleManifestSync: could not write stub for %s: %v\n", f.Name, err)
		}
		added = append(added, f.Name)
	}
	if len(added) > 0 {
		fmt.Printf("[Manifest] Synced: added %v\n", added)
	}
}

// handleShardDelete removes all locally-stored shards for the file identified
// by contentHash. Triggered by a ShardDelete broadcast from the file owner.
// The message itself is unsigned, so shards are only removed once the owner's
// signed tombstone shows up in the manifest and nobody else still has the file live
func handleShardDelete(msg *api.Message) {
	d, err := msg.GetShardDeleteData()
	if err != nil {
		fmt.Printf("handleShardDelete: bad message: %v\n", err)
		return
	}
	if !filesystem.IsValidContentHash(d.ContentHash) {
		return
	}
	// The owner broadcasts the manifest just before this, so give it a moment to land
	for attempt := 0; attempt < shardDeleteAttempts; attempt++ {
		if contentHashTombstoned(d.ContentHash) {
			transfer.DeleteLocalShards(d.ContentHash)
			return
		}
		time.Sleep(shardDeleteRetryDelay)
	}
	fmt.Printf("handleShardDelete: ignoring delete for %s, no signed tombstone in manifest\n", transfer.ShortHash(d.ContentHash))
}

const (
	shardDeleteAttempts   = 5
	shardDeleteRetryDelay = 2 * time.Second
)

// contentHashTombstoned reports whether some user has a signed delete for the
// hash and no user still has it live
func contentHashTombstoned(contentHash string) bool {
	aesKey, err := filesystem.LoadOrCreateNetworkKey(shared.NetworkKeyPath())
	if err != nil {
		return false
	}
	manifest, err := filesystem.ReadNetworkManifest(shared.MosaicDir(), aesKey)
	if err != nil {
		return false
	}
	tombstoned := false
	for _, user := range manifest.Users {
		if user == nil {
			continue
		}
		record := user.Records[contentHash]
		if record == nil {
			continue
		}
		if !record.Deleted {
			return false
		}
		tombstoned = true
	}
	return tombstoned
}

// recordShardHolderForPeer records that the peer reached via peerID holds
// shardIndex for contentHash. It records the peer's STABLE STUN node ID (resolved
// from the live session), not the ephemeral P2P id, so the entry stays valid
// across the peer's future reconnections. If the peer's stable id isn't known yet
// (handshake not complete), it skips rather than recording a soon-stale id.
func recordShardHolderForPeer(client *p2p.Client, contentHash string, shardIndex int, peerID string) {
	if client == nil {
		return
	}
	stunNodeID := client.StunNodeIDForPeer(peerID)
	if stunNodeID == "" {
		return // stable identity not established yet — don't record an ephemeral id
	}
	mosaicDir := shared.MosaicDir()
	aesKey, err := filesystem.LoadOrCreateNetworkKey(shared.NetworkKeyPath())
	if err != nil {
		fmt.Printf("recordShardHolderForPeer: could not load network key: %v\n", err)
		return
	}
	nm, changed, err := filesystem.RecordShardHolderAndWrite(mosaicDir, aesKey, contentHash, shardIndex, stunNodeID)
	if err != nil {
		fmt.Printf("recordShardHolderForPeer: could not write manifest: %v\n", err)
		return
	}
	if changed {
		// Async: this fires from the shard-store hot path during an upload (once per
		// shard), and the send can be slow for a large manifest — never block the
		// transfer on it.
		go BroadcastNetworkManifest(nm)
	}
}

// recordShardInManifest records that THIS node holds shardIndex for contentHash,
// keyed by our own stable STUN node ID, then writes and broadcasts the manifest.
func recordShardInManifest(client *p2p.Client, contentHash string, shardIndex int) {
	nodeID := ""
	if client != nil {
		nodeID = client.GetNodeID()
	}
	if nodeID == "" {
		return // no stable identity (not joined) — don't record a placeholder id
	}
	mosaicDir := shared.MosaicDir()
	aesKey, err := filesystem.LoadOrCreateNetworkKey(shared.NetworkKeyPath())
	if err != nil {
		fmt.Printf("recordShardInManifest: could not load network key: %v\n", err)
		return
	}
	nm, changed, err := filesystem.RecordShardHolderAndWrite(mosaicDir, aesKey, contentHash, shardIndex, nodeID)
	if err != nil {
		fmt.Printf("recordShardInManifest: could not write manifest: %v\n", err)
		return
	}
	if changed {
		// Async: this fires from the shard-store hot path during an upload (once per
		// shard), and the send can be slow for a large manifest — never block the
		// transfer on it.
		go BroadcastNetworkManifest(nm)
	}
}

// handlePeerLeft runs when a peer is evicted (pong timeout or graceful leave).
// It re-routes any locally held shards that now map to a different peer under the
// updated routing.
//
// It deliberately does NOT remove the departed peer from the ShardMap. Holders
// are now keyed by stable STUN node ID: a peer going offline hasn't stopped
// holding its shards, and G-set removal doesn't converge anyway (a merge from any
// peer that didn't see the removal re-adds it). The ShardMap is treated as
// add-only claims, verified at point of use — the storage audit proves possession
// and locally suppresses any peer caught lying (see storageAudit.go).
func handlePeerLeft(peerID string, mosaicDir string, client *p2p.Client) {
	// Rebuild sorted peer ordering without the departed peer.
	ourID := client.GetID()
	connected := client.GetConnectedPeers()
	if len(connected) == 0 {
		fmt.Printf("[P2P] Last peer left — holding all shards locally\n")
		return
	}
	ids := make([]string, 0, len(connected)+1)
	ids = append(ids, ourID)
	for _, p := range connected {
		ids = append(ids, p.ID)
	}
	sort.Strings(ids)
	numPeers := len(ids)
	ourIndex := 0
	for i, id := range ids {
		if id == ourID {
			ourIndex = i
			break
		}
	}

	// Stream any locally held shard that now maps to a different peer.
	entries, err := os.ReadDir(transfer.ShardsDir())
	if err != nil {
		return
	}
	sent := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fileHash := e.Name()
		meta := transfer.FindShardMetaByHash(fileHash)
		if meta == nil {
			continue
		}

		// If we own this file, regenerate any shards missing from our local disk
		// before re-routing, so a departure can't leave a shard index with no
		// holder as long as we can still reconstruct. No-op for non-owners (the
		// decrypt fails) and when we already hold every shard (the common case
		// for an uploader).
		if regenerated, rerr := transfer.RepairShardFile(fileHash); rerr != nil {
			fmt.Printf("[Repair] %s: %v\n", fileHash[:8], rerr)
		} else if len(regenerated) > 0 {
			fmt.Printf("[Repair] %s: regenerated %d shard(s) after %s left\n",
				fileHash[:8], len(regenerated), transfer.ShortPeer(peerID))
		}

		for shardIdx := 0; shardIdx < meta.TotalShards; shardIdx++ {
			shardPath := fmt.Sprintf("%s/%s/shard%d_%s.dat",
				transfer.ShardsDir(), fileHash, shardIdx, fileHash)
			if _, err := os.Stat(shardPath); err != nil {
				continue
			}
			targetIndex := shardIdx % numPeers
			if targetIndex == ourIndex {
				continue
			}
			go transfer.StreamShardToPeer(fileHash, meta, shardIdx, ids[targetIndex], client)
			sent++
		}
	}
	fmt.Printf("[P2P] Peer %s left — re-routed %d shards across %d remaining peers\n",
		transfer.ShortPeer(peerID), sent, len(connected))
}

// redistributeShardsToNewPeer scans locally stored shards and sends to peerID
// any shard whose index maps to that peer under the routing rule:
//
//	targetPeerIndex = shardIndex % numPeers
//
// Peers are ordered by sorting all node IDs (ours + connected peers) lexicographically,
// giving a stable assignment that every node in the network can compute independently.
// Called from OnHandshakeDone so both the encrypted session and UDP path are ready.
func redistributeShardsToNewPeer(peerID string, client *p2p.Client) {
	// Wait for the QUIC connection before streaming. The QUIC dial is launched
	// concurrently from completeHandshake and typically completes in <500ms, but
	// redistribution goroutines would otherwise call OpenShardStream in microseconds
	// and always fall back to UDP. On strict NAT networks (university WiFi, etc.)
	// Droplet's outbound UDP to Mac is blocked, so only the QUIC path works.
	quicDeadline := time.Now().Add(3 * time.Second)
	for !client.HasQUICConnection(peerID) {
		if time.Now().After(quicDeadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Build stable ordering: our ID + all current peer IDs, sorted.
	ourID := client.GetID()
	connected := client.GetConnectedPeers()
	ids := make([]string, 0, len(connected)+1)
	ids = append(ids, ourID)
	for _, p := range connected {
		ids = append(ids, p.ID)
	}
	sort.Strings(ids)

	numPeers := len(ids)
	peerIdx := -1
	for i, id := range ids {
		if id == peerID {
			peerIdx = i
			break
		}
	}
	if peerIdx == -1 {
		return
	}

	entries, err := os.ReadDir(transfer.ShardsDir())
	if err != nil {
		return
	}

	sent := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fileHash := e.Name()
		meta := transfer.FindShardMetaByHash(fileHash)
		if meta == nil {
			fmt.Printf("[P2P] Redistribution: no meta.json for %s — skipping\n", fileHash[:12])
			continue
		}
		for shardIdx := 0; shardIdx < meta.TotalShards; shardIdx++ {
			if shardIdx%numPeers != peerIdx {
				continue
			}
			shardPath := fmt.Sprintf("%s/%s/shard%d_%s.dat",
				transfer.ShardsDir(), fileHash, shardIdx, fileHash)
			if _, err := os.Stat(shardPath); err != nil {
				continue // we don't have this shard locally
			}
			go transfer.StreamShardToPeer(fileHash, meta, shardIdx, peerID, client)
			sent++
		}
	}
	fmt.Printf("[P2P] Redistribution to %s: queued %d shards (%d peers total)\n", transfer.ShortPeer(peerID), sent, numPeers)
}

// handleShardResponse processes a shard received in reply to a ShardRequest.
// It stores the shard bytes locally and triggers reconstruction if enough
// data shards are now present.
func handleShardResponse(msg *api.Message) {
	d, err := msg.GetShardResponseData()
	if err != nil || !d.Found || len(d.Data) == 0 {
		return
	}
	if !filesystem.IsValidContentHash(d.FileHash) || d.ShardIndex < 0 || d.ShardIndex >= transfer.TotalShards {
		return
	}
	// Unrequested responses must not overwrite a shard we already hold
	if transfer.HasLocalShard(d.FileHash, d.ShardIndex) {
		return
	}

	// Look up file metadata so StoreShardData can write the meta.json.
	meta := transfer.FindShardMetaByHash(d.FileHash)
	if meta == nil {
		// No local meta yet — try to find the file entry in the network manifest.
		mosaicDir := shared.MosaicDir()
		aesKey, kerr := filesystem.LoadOrCreateNetworkKey(shared.NetworkKeyPath())
		if kerr != nil {
			return
		}
		nm, merr := filesystem.ReadNetworkManifest(mosaicDir, aesKey)
		if merr != nil {
			return
		}
		for _, f := range filesystem.AllNetworkFiles(nm) {
			if f.ContentHash == d.FileHash {
				transfer.StoreShardData(d.FileHash, f.Name, f.Size, d.ShardIndex,
					transfer.DataShards, transfer.TotalShards, d.Data)
				return
			}
		}
		fmt.Printf("handleShardResponse: no metadata found for hash %s\n", transfer.ShortHash(d.FileHash))
		return
	}

	transfer.StoreShardData(d.FileHash, meta.FileName, meta.FileSize, d.ShardIndex,
		meta.TotalDataShards, meta.TotalShards, d.Data)
}

// announceIdentity broadcasts our account public key to all peers so they can
// record which P2P connection belongs to which account identity.
func announceIdentity(client *p2p.Client) {
	s, err := helpers.LoadSession()
	if err != nil {
		return
	}
	msg := api.NewIdentityAnnounceMessage(s.PublicKey)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := client.SendToAllPeers(msg); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// handleIdentityChallenge responds to an IdentityChallenge by signing the nonce
// with our private key and broadcasting the response to all peers.
func handleIdentityChallenge(msg *api.Message, client *p2p.Client) {
	d, err := msg.GetIdentityChallengeData()
	if err != nil {
		return
	}
	nonceBytes, err := hex.DecodeString(d.Nonce)
	if err != nil {
		return
	}
	kp, err := filesystem.LoadOrCreateUserKey(shared.UserKeyPath())
	if err != nil {
		return
	}
	h := sha256.Sum256(nonceBytes)
	sig, err := ecdsa.SignASN1(rand.Reader, kp.Private, h[:])
	if err != nil {
		return
	}
	s, err := helpers.LoadSession()
	if err != nil {
		return
	}
	resp := api.NewIdentityResponseMessage(s.PublicKey, d.Nonce, hex.EncodeToString(sig))
	client.SendToAllPeers(resp) //nolint:errcheck — best-effort
}

// parsePublicKeyHex converts a hex PKIX DER public key string to *ecdsa.PublicKey.
func parsePublicKeyHex(pubKeyHex string) (*ecdsa.PublicKey, error) {
	der, err := hex.DecodeString(pubKeyHex)
	if err != nil {
		return nil, err
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("not an ECDSA public key")
	}
	return ecPub, nil
}
