# Mosaic STUN Server

The STUN (Session Traversal Utilities for NAT) server is the coordination point that lets two nodes behind different NAT routers find and connect to each other directly over UDP. It also manages leader election and re-election when the network leader disconnects.

---

## What Problem It Solves

When two computers are on different networks, their routers block unsolicited incoming connections. UDP hole punching works around this:

1. Both nodes connect outward to the STUN server (both routers open an outbound hole)
2. The STUN server tells each node the other's public IP:port
3. Both nodes send a UDP packet directly to each other simultaneously — each packet arrives through the hole the other side opened
4. The connection is established

After pairing, all file transfer, manifest sync, and peer ping/pong go directly between the nodes. The STUN server stays in the picture only to track liveness (via leader pings) and handle leader re-election.

---

## NAT Traversal Fallback Chain

Direct hole-punching works for most NAT configurations, but fails in two specific cases: symmetric NAT on both sides (each router picks a different external port per destination, so neither side can predict the other's port) and networks that block UDP entirely. Mosaic falls back in three tiers, driven by `tickPeerPings` in `internal/p2p/connection_handler.go`:

| Tier | Mechanism | When it activates | What it survives |
|------|-----------|-------------------|-----------------|
| 1 | **Direct UDP** (hole-punch via STUN) | Immediately on peer assignment | Most NAT types, including symmetric NAT against a cone or public peer |
| 2 | **UDP relay** (`mosaic-turn`, port 3479) | No direct pong for `directTimeout` (15s) | Symmetric NAT on both sides, as long as UDP gets out |
| 3 | **TCP relay** (TLS, port 443) | UDP relay unavailable, the peer has no allocation there, or the relay stays unverified for `relayVerifyTimeout` (8s) | Networks that block all UDP |

A relay only counts as working once a pong comes back over it (`PeerInfo.RelayVerified`). The old TURN implementation marked a peer relayed as soon as the relay dial succeeded, so a half-open session blocked the fall-through to TCP and the peer was evicted. That can't happen now: an unverified UDP relay always drops to TCP.

A relayed peer is not stuck there. Every ping tick, `tryPromoteToDirectUDP` sends an encrypted ping straight to the peer's last known address. If a pong comes back directly, the peer moves back to direct UDP and QUIC.

A relayed session takes about 20s to come up (`directTimeout` rounded up to the 10s ping tick). Direct sessions come up in under 2s.

### Tier 1 — Direct UDP

STUN exchanges each peer's public IP:port. Both sides send UDP punch packets simultaneously to open holes in their routers, then communicate directly. The STUN server is not involved in data transfer after this point.

Two Linux-based NATs can fail to punch even when both preserve ports: the first unsolicited packet leaves a conntrack entry on the other router, which then remaps its host's outbound port. The punches have to cross in flight. When they don't, the UDP relay covers the gap and promotion recovers the direct path later. A low-TTL first punch would fix this at the source; it is not implemented.

### Tier 2 — UDP relay

The relay lives in `internal/turn` (server and client) and `cmd/mosaic-turn`. The P2P side is `internal/p2p/turn.go`. It is a custom protocol, not RFC 5766 TURN.

Every node holds **one allocation**, keyed by its P2P ID, made as soon as STUN registration succeeds (`startTURN`). Allocating eagerly means the receiving side is reachable through the relay before anyone needs it. The client refreshes every 15s and reallocates immediately if the server says the allocation is gone (for example after a server restart).

Frames are `['M' 'T'][op][body]`, one per datagram:

| Op | Direction | Body | Meaning |
|---|---|---|---|
| `ALLOCATE` | client → server | `[idLen u8][id][cookie 0 or 16]` | Claim an ID. The first try has no cookie. |
| `CHALLENGE` | server → client | `[cookie 16]` | Stateless HMAC cookie bound to source IP:port, ID and a 30s window |
| `ALLOCATED` | server → client | `[token 16]` | Secret token for this allocation |
| `REFRESH` / `REFRESHED` | both | `[token 16]` / empty | Keepalive |
| `SEND` | client → server | `[token 16][targetLen u8][target][payload]` | Relay to a peer ID |
| `DATA` | server → client | `[senderLen u8][sender][payload]` | Relayed frame, sender vouched for by the server |
| `ERROR` | server → client | `[code u8][idLen u8][id]` | `TargetUnknown`, `IDTaken`, `NoAllocation`, `AllocationLimit` |

Design points and why:

- **Cookie round trip.** A spoofed source IP can't complete the challenge, so it can't claim someone else's ID.
- **Token on every SEND.** The server identifies the sender by token, not by a sender field or a source address. A NAT rebinding just moves the allocation to the new address.
- **Immediate `TargetUnknown`.** If the target has no allocation (its UDP to the relay is blocked), the sender learns in one round trip and drops to the TCP relay instead of waiting out `relayVerifyTimeout`. At most one per 500ms per sender.
- **One read loop on the server.** Frames are forwarded in the order they arrive. The old server spawned a goroutine per packet and reordered them.
- **Limits** (`ServerConfig` in `internal/turn/server.go`): 10 allocations per IP, a token bucket of 8 MB/s with a 16 MB burst per allocation, and 60s idle expiry. `-no-rate-limit` lifts the per-IP cap for local testing.

When a peer switches onto either relay, `kickRelayedPeer` resends `HandshakeInit` and a ping over it every tick until the session is up. Without this, two peers whose direct `HandshakeInit` was lost could never form a session over a relay. QUIC is not dialed toward relayed peers, since that dial can't get through.

The UDP relay is configured by `DefaultTURNServer` in `internal/cli/shared/paths.go` and can be overridden with `MOSAIC_TURN_SERVER` (`off` disables it). If the relay can't be reached, the client retries every 30s and uses the TCP relay meanwhile.

### Tier 3 — TCP relay (TLS)

The TCP relay listens on port 443 with TLS — firewalls almost universally allow outbound TCP 443, treating it as normal HTTPS traffic, so this tier survives networks that block UDP entirely. The client's relay address (`DefaultTCPRelayServer`, overridable with `MOSAIC_TCP_RELAY_SERVER`) must match `mosaic-stun`'s `-relay-port` (default 443).

Neither relay inspects payloads. All peer-to-peer data is AES-256-GCM encrypted via the X25519 session key before it touches a relay, so the relay server can only see peer IDs and packet sizes, not content. `InsecureSkipVerify` is used on the TLS connection because the relay cert is self-signed — this is safe given the end-to-end encryption above it.

### Why not just always use the TCP relay?

Both relays are registered at STUN connection time (so the server can forward inbound messages immediately), but a peer's traffic path only switches to a relay when direct UDP fails. Direct UDP is preferred because:

- Lower latency — no relay hop
- Lower server cost — relay traffic is bandwidth the server has to pay for
- QUIC bulk transfer (shard chunks) runs over UDP; routing through a TCP relay adds framing overhead

---

## Message Flow

```
Node A                    STUN Server                Node B
  │                           │                         │
  │── ClientRegister ─────────►│                         │
  │◄── RegisterSuccess ────────│                         │
  │    { id, queuePosition:1 }│                         │
  │◄── AssignedAsLeader ───────│                         │
  │                           │                         │
  │  (A keeps pinging STUN every 10s as leader)         │
  │                           │◄──── ClientRegister ─────│
  │                           │──── RegisterSuccess ────►│
  │                           │     { id, queuePosition:2}
  │◄── PeerAssignment ─────────│                         │
  │    { peerAddr: B }        │──── PeerAssignment ─────►│
  │                           │     { peerAddr: A }     │
  │                           │                         │
  │── UDP punch ──────────────────────────────────────►│
  │◄──────────────────────────────────────── UDP punch ─│
  │                           │                         │
  │◄══════════════ Direct P2P connection established ═══►│
  │                           │                         │
  │  (A pings STUN every 10s)  │  (B pings A every 10s) │
  │── ClientPing ─────────────►│                         │
  │                           │     B stops pinging STUN │
```

---

## Liveness Model (Decentralized)

Mosaic uses a hybrid model: STUN tracks only the leader; peers track each other directly.

| Node role | Pings STUN? | Pings peers? |
|-----------|-------------|--------------|
| Leader    | Yes, every 10s | Yes, every 10s |
| Member    | No (stops after pairing) | Yes, every 10s |

**Why members stop pinging STUN:** Mosaic is a decentralized network. Once nodes are connected peer-to-peer, they should not depend on the central STUN server for liveness. STUN only needs to know the leader is alive — it uses that to drive re-election when the leader disappears.

**Peer timeout:** Any peer that doesn't pong within 30 seconds is evicted. The P2P client pings every 10 seconds, so there is a 3-missed-pings grace period before eviction.

---

## Leader Election

### Initial Assignment

The first node to connect is assigned as **leader** (queue position 1). Subsequent nodes are paired with the leader directly via `PeerAssignment`.

### Membership & Mesh Formation (STUN-authoritative)

Nodes form a full mesh: every node connects directly to every other. STUN drives this so it does not depend on the leader staying alive during formation. On each registration, in addition to pairing the joiner with the leader, STUN **distributes the full roster** (`distributeRoster`):

- the joiner receives a `CurrentMembers` message listing every other active member, and
- each existing member receives a `NewPeerJoiner` message announcing the joiner.

Both messages carry IP:port pairs; the client connects to each peer it doesn't already know. The leader *also* gossips the same `CurrentMembers`/`NewPeerJoiner` (via `leaderHandleJoiner`), so the two sources overlap — the client's `addRosterPeer` is **idempotent** (first assignment wins; a peer already connecting or connected is never re-added), so the overlap causes no duplicate connections or session resets.

**Why STUN-authoritative:** previously only the leader gossiped membership. If the leader died mid-formation, members that hadn't yet received the gossip never learned about each other. With STUN distributing the roster directly, the mesh forms even if the leader is slow or dies right after pairing.

### Queue Positions

Every client receives a **queue position** from STUN on registration — a server-assigned integer starting at 1. Queue positions are monotonically increasing and cannot be influenced by clients (a client's self-reported `nodeID` only reclaims *its own* prior position — see [Queue-Position Persistence](#queue-position-persistence-across-restarts)). The leader always has the lowest queue position among active nodes.

### Leader Re-election: STUN-driven (leader dies while STUN is running)

All clients keep pinging the STUN server after pairing. When the cleanup routine detects the leader has stopped pinging (inactive for >30 seconds), it:

1. Removes the dead leader from its client map
2. Sorts remaining active clients by queue position (ascending)
3. Promotes the client with the **lowest queue position** as the new leader — sends `AssignedAsLeader`
4. Re-pairs all other clients with the new leader — sends them new `PeerAssignment` messages pointing to the new leader

No client votes, no `LeaderLost` messages, no consensus required. STUN is the sole authority. A client cannot self-promote.

**Example:** Nodes A(pos 1), B(pos 2), C(pos 3) are connected. A stops pinging → STUN removes A, promotes B, re-pairs C with B.

### Leader Re-election: Peer-driven (leader dies while STUN is running, from member perspective)

If a member's leader peer stops ponging (30s timeout):

1. Member evicts the dead peer locally
2. Member immediately re-registers with STUN (`ClientRegister`)
3. STUN sees the re-registration and pairs the member with whoever is now the leader (or promotes the member if it has the lowest remaining queue position)

This is a recovery path — STUN is still running and authoritative. The member simply signals "I lost my leader, please re-pair me."

### Leader Reconnects to STUN (STUN goes down and comes back)

If the leader's STUN pings fail 3 times in a row:

1. Leader marks STUN as unreachable and starts a background retry loop
2. Every 30 seconds, the leader attempts `ClientRegister` again
3. When STUN responds, the leader re-registers (STUN recognises the IP:port and refreshes the record without changing the queue position)
4. Peer-to-peer connections between leader and members remain unaffected during this outage

---

## Security Against Malicious Actors

| Threat | Mitigation |
|---|---|
| Node claims a lower queue position to become leader | Queue positions are assigned server-side; clients cannot influence them |
| Node sends fake disconnect to trigger leader change | No client-initiated leader change — only STUN's cleanup routine triggers election |
| Node repeatedly re-registers to reset queue position | Re-registration (same IP:port) refreshes the existing record without changing queue position |
| One machine flooding the network with fake identities (Sybil) | Per-IP concurrent registration cap (default 10); excess registrations are rejected with `RATE_LIMITED` |
| Client spamming STUN with pings to waste CPU | Pings arriving faster than every 5 seconds from the same client are silently dropped |
| Peer lying about holding shards it doesn't have | Shard probe challenge (nonce + SHA-256 proof); 3 consecutive failures evict the peer |
| Peer refusing to respond to shard probes | Treated the same as a wrong-hash response — counts toward the 3-strike eviction |

### Dev bypass for rate limits

Both the per-IP cap and ping rate limit are disabled when the STUN server is started with `--no-rate-limit` or `MOSAIC_STUN_NO_RATE_LIMIT=1`. Use this when running multiple test nodes on the same machine locally.

---

## Queue-Position Persistence (across restarts)

STUN persists the `nodeID → queuePosition` map to disk (`-position-store`, default `/var/run/mosaic/stun-positions.json`) and reloads it on startup. Each client sends a stable per-machine `nodeID` — a random 16-byte value persisted at `~/.mosaic-stun-id`, created on first join — in its `ClientRegister`. When a node with a known `nodeID` registers (e.g. after a server restart), STUN **reclaims its original position** instead of assigning a fresh one. The queue counter is seeded above the highest restored position so new joiners never collide with a reclaimed one.

This addresses both restart-race limitations that were previously open:

- **Member positions survive restarts.** A member that re-registers after the server restarts gets its *original* position back, not a fresh one — so election ordering is preserved.
- **Leadership converges to the correct node.** Because positions are restored, the lowest-position node is again the rightful leader, and STUN's election (which sorts by position) selects it.

**Residual gaps (documented, not fixed):**

- **No live demotion.** If a higher-position node happens to re-register *first* after a restart, it becomes leader transiently (STUN promotes the first registrant when it has no leader). The rightful lower-position node reclaims its position on its own re-registration, but leadership only transfers to it at the *next* election (when the transient leader dies) — there is no "you are no longer leader" message to demote a live leader on the spot.
- **`nodeID` travels in plaintext UDP.** An on-path observer could capture a node's `nodeID` and impersonate it to steal its position. `nodeID`s are random and never broadcast, so targeting a *specific* victim's position requires observing that victim's registration — the same exposure as the plaintext STUN control channel below. Wrapping STUN in DTLS would close this.

### ⚠️ No transport security

STUN messages are sent over plain UDP with no TLS or DTLS. In production, this should be wrapped in DTLS.

---

## Non-JSON Packet Filtering

Port 3478 is the well-known STUN port, so the server occasionally receives non-JSON UDP datagrams — null-byte probes, QUIC Initial packets from random scanners, and STUN/RFC-5389 binary frames from other software. The server silently drops any packet whose first byte is not `{` (0x7B) before attempting JSON deserialization. This prevents log spam from parse errors on malformed or binary payloads.

### ⚠️ Single point of coordination

STUN is not replicated. If STUN is down for more than 30 seconds, leader re-election cannot happen (though existing peer-to-peer connections continue to work). Consider running a secondary STUN instance behind a DNS failover for production deployments.

---

## Running

```bash
# Default ports (STUN on 3478, TCP relay on 443)
go run ./cmd/mosaic-stun

# Local dev with multiple test nodes on the same machine
MOSAIC_STUN_NO_RATE_LIMIT=1 go run ./cmd/mosaic-stun
# or equivalently:
go run ./cmd/mosaic-stun --no-rate-limit
```

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `-port` | `3478` | UDP port to listen on |
| `-relay-port` | `443` | TCP relay port (TLS); `0` to disable |
| `--no-rate-limit` | off | Disable per-IP registration cap and ping rate limit (local dev) |

**Environment variables:**

| Variable | Effect |
|---|---|
| `MOSAIC_STUN_NO_RATE_LIMIT=1` | Same as `--no-rate-limit` |

---

## Client Timeout & Liveness

- Leader clients that haven't pinged STUN in **30 seconds** are removed as inactive
- Member clients are **not** tracked by STUN after pairing — they ping peers directly
- The leader pings STUN every **10 seconds** to stay registered
- All clients ping each peer every **10 seconds**; a peer that doesn't pong in **30 seconds** is evicted

---

## Security Properties

| Property | Status |
|---|---|
| Leader election manipulation | ✅ Server-assigned queue positions, STUN-driven election |
| Shard data encrypted in transit | ✅ AES-256-GCM session encryption |
| Shard integrity verification | ✅ SHA-256 content hash checked after every download |
| Shard possession proof | ✅ Nonce-based probe challenge, driven by a periodic background audit (requires deterministic shard encryption so honest copies hash equal) |
| Fake shard peer eviction | ✅ 3 consecutive probe failures → peer evicted |
| Sybil attack (one machine, many identities) | ✅ Per-IP concurrent registration cap (default 10) |
| STUN ping flood | ✅ Pings accepted at most once per 5 seconds per client |
| TCP relay connection flood | ✅ Hard cap of 200 concurrent relay connections |
| File history forgery | ✅ ECDSA-signed manifest blocks; signatures verified by peers |
| STUN-restart leadership race | ⚠️ Positions now persist (`nodeID → queuePosition`), so leadership converges to the rightful node at the next election; a higher-position node re-registering first still leads transiently (no live demotion) |
| Member queue position preserved across STUN restart | ✅ Persisted per `nodeID`; a returning member reclaims its original position |
| Mesh formation robustness | ✅ STUN distributes the full roster directly, so the mesh forms even if the leader dies mid-formation |
| P2P data transport security | ✅ AES-256-GCM session key derived via X25519 (ephemeral Diffie-Hellman); all peer messages encrypted |
| UDP relay payload security | ✅ Relay only sees AES-256-GCM ciphertext — encryption happens before the relay layer |
| UDP relay ID hijacking | ✅ Allocation needs a cookie bound to the source address, and every SEND carries a secret per-allocation token |
| UDP relay abuse | ✅ 10 allocations per IP, 8 MB/s per allocation (16 MB burst), 60s idle expiry |
| TCP relay payload security | ✅ TLS transport + AES-256-GCM payload encrypted end-to-end |
| STUN control channel | ⚠️ Plain UDP — registration and ping messages to the STUN server are unencrypted JSON (no file data, only IP:port pairs) |
| Control-message injection | ✅ Post-handshake control messages and shard frames must arrive inside the AES-256-GCM session envelope; plaintext is accepted only for the handshake bootstrap and pre-session pings, so spoofed `NodeLeave`/`ShardRequest`/`ShardDelete`/etc. are dropped |
| Peer identity binding / MITM | ✅ `HandshakeInit` is signed with the account ECDSA key over the ephemeral DH key; a handshake with a missing/invalid signature is rejected, so a MITM can't impersonate an account or splice a session. Requires login to join (every peer must have an account key) |
| Metadata privacy (who talks to whom) | ⚠️ STUN server sees IP:port pairs during pairing |
