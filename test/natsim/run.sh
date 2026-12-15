#!/usr/bin/env bash
# Runs two Mosaic peers behind simulated NATs in Docker and checks which path they end up on.
#
#   ./test/natsim/run.sh [scenario ...]        # no arguments runs every scenario
#   NATSIM_KEEP=1 ./test/natsim/run.sh <one>   # leave the containers up for poking at
#
# Topology, every box is a container:
#
#   peer-a ── lan-a ── router-a ─┐
#                                 ├── public ── server (STUN + TCP relay :443, UDP relay :3479, echo)
#   peer-b ── lan-b ── router-b ─┘
#
# A "public" peer skips the router and sits on the public network itself.
# Routers NAT with iptables: "symmetric" is MASQUERADE --random-fully, which gives
# every new destination a fresh random port, and "cone" is plain MASQUERADE, which
# keeps the source port. Conntrack only lets replies in from the exact address and
# port contacted, in both modes. Every router adds 25 ms of latency on its public
# side so simultaneous hole punches can cross in flight, like on a real network.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
HERE="${ROOT}/test/natsim"
IMAGE="mosaic-natsim"
SERVER_IP="10.99.0.10"
LATENCY="${NATSIM_LATENCY:-25ms}"
LOG_DIR="${NATSIM_LOG_DIR:-${HERE}/logs}"
ARCH="$(docker info --format '{{.Architecture}}')"
case "${ARCH}" in
  aarch64|arm64) GOARCH=arm64 ;;
  x86_64|amd64)  GOARCH=amd64 ;;
  *) echo "unsupported docker arch ${ARCH}"; exit 1 ;;
esac

build() {
  echo "Building linux/${GOARCH} binaries..."
  mkdir -p "${HERE}/bin"
  (cd "${ROOT}" && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${GOARCH} go build -o "${HERE}/bin/mosaic-stun" ./cmd/mosaic-stun && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${GOARCH} go build -o "${HERE}/bin/mosaic-turn" ./cmd/mosaic-turn && \
    CGO_ENABLED=0 GOOS=linux GOARCH=${GOARCH} go build -o "${HERE}/bin/natpeer" ./test/natsim/natpeer)
  docker build -q -t "${IMAGE}" "${HERE}" >/dev/null
}

teardown() {
  docker rm -f peer-a peer-b router-a router-b mosaic-server >/dev/null 2>&1 || true
  docker network rm mosaic-lan-a mosaic-lan-b mosaic-public >/dev/null 2>&1 || true
}

peer_ip() {
  local side="$1" mode="$2"
  if [ "${mode}" = public ]; then
    [ "${side}" = a ] && echo 10.99.0.21 || echo 10.99.0.22
  else
    [ "${side}" = a ] && echo 10.10.1.10 || echo 10.10.2.10
  fi
}

# add_side <a|b> <symmetric|cone|public>
add_side() {
  local side="$1" mode="$2"
  local subnet_octet=1 router_public=10.99.0.2
  if [ "${side}" = b ]; then subnet_octet=2; router_public=10.99.0.3; fi
  local lan="mosaic-lan-${side}" router_lan="10.10.${subnet_octet}.2"

  if [ "${mode}" = public ]; then
    docker run -d --name "peer-${side}" --cap-add NET_ADMIN --network mosaic-public \
      --ip "$(peer_ip "${side}" public)" "${IMAGE}" sleep infinity >/dev/null
    docker exec "peer-${side}" tc qdisc add dev eth0 root netem delay "${LATENCY}"
    return
  fi

  docker network create --subnet "10.10.${subnet_octet}.0/24" "${lan}" >/dev/null
  docker run -d --name "router-${side}" --cap-add NET_ADMIN --sysctl net.ipv4.ip_forward=1 \
    --network mosaic-public --ip "${router_public}" "${IMAGE}" sleep infinity >/dev/null
  docker network connect --ip "${router_lan}" "${lan}" "router-${side}"
  local masquerade="-j MASQUERADE"
  if [ "${mode}" = symmetric ]; then masquerade="-j MASQUERADE --random-fully"; fi
  docker exec "router-${side}" sh -c "
    PUBLIC_IF=\$(ip -o -4 addr show | awk '/ ${router_public}\\// {print \$2}')
    iptables -t nat -A POSTROUTING -o \"\${PUBLIC_IF}\" ${masquerade}
    iptables -P FORWARD ACCEPT
    tc qdisc add dev \"\${PUBLIC_IF}\" root netem delay ${LATENCY}"

  docker run -d --name "peer-${side}" --cap-add NET_ADMIN --network "${lan}" \
    --ip "$(peer_ip "${side}" "${mode}")" "${IMAGE}" sleep infinity >/dev/null
  # The LAN bridge has a Docker gateway too, so route through our router and
  # block the Docker gateway so nothing can bypass the NAT
  docker exec "peer-${side}" sh -c "ip route replace default via ${router_lan} &&
    iptables -A OUTPUT -d 10.10.${subnet_octet}.1 -j DROP"
}

# setup <mode a> <mode b>
setup() {
  teardown
  docker network create --subnet 10.99.0.0/24 mosaic-public >/dev/null
  docker run -d --name mosaic-server --network mosaic-public --ip "${SERVER_IP}" "${IMAGE}" sh -c \
    "mosaic-stun -port 3478 -relay-port 443 -no-rate-limit -position-store '' > /tmp/stun.log 2>&1 &
     mosaic-turn -public-ip ${SERVER_IP} -no-rate-limit > /tmp/turn.log 2>&1 &
     exec natpeer -mode echo -echo-ports 5000,5001" >/dev/null
  add_side a "$1"
  add_side b "$2"
}

# Drops the UDP relay port at router-b, as if UDP to the relay were firewalled on that side
block_turn_at_b() {
  docker exec router-b iptables -I FORWARD -p udp --dport 3479 -j DROP
}

# Blocks all UDP between router-a and the public peer-b for some seconds, then lifts it.
# Inbound is dropped in the raw table so it never leaves a conntrack entry behind
block_direct_for() {
  local seconds="$1" other
  other="$(peer_ip b public)"
  docker exec router-a sh -c "
    iptables -t raw -I PREROUTING -s ${other} -p udp -j DROP
    iptables -I FORWARD -d ${other} -p udp -j DROP"
  (sleep "${seconds}"; docker exec router-a sh -c "
    iptables -t raw -D PREROUTING -s ${other} -p udp -j DROP
    iptables -D FORWARD -d ${other} -p udp -j DROP"
   echo "NATTEST direct path between a and b unblocked after ${seconds}s") &
}

probe() {
  docker exec peer-a natpeer -mode probe -echo-host "${SERVER_IP}" -echo-ports 5000,5001 | grep -E "mapping|verdict|dropped|through"
}

# run_peers <scenario> <expected path> <turn on|off>
run_peers() {
  local scenario="$1" expect="$2" use_turn="$3"
  local turn_flag="-turn ${SERVER_IP}:3479"
  if [ "${use_turn}" = off ]; then turn_flag=""; fi
  mkdir -p "${LOG_DIR}"
  docker exec peer-a natpeer -mode peer -name a -stun "${SERVER_IP}:3478" ${turn_flag} \
    -tcp-relay "${SERVER_IP}:443" -expect-path "${expect}" > "${LOG_DIR}/${scenario}-a.log" 2>&1 &
  local pid_a=$!
  sleep 1
  docker exec peer-b natpeer -mode peer -name b -stun "${SERVER_IP}:3478" ${turn_flag} \
    -tcp-relay "${SERVER_IP}:443" -expect-path "${expect}" > "${LOG_DIR}/${scenario}-b.log" 2>&1 &
  local pid_b=$!
  local status_a=0 status_b=0
  wait "${pid_a}" || status_a=$?
  wait "${pid_b}" || status_b=$?
  docker exec mosaic-server cat /tmp/turn.log > "${LOG_DIR}/${scenario}-turn-server.log" 2>&1 || true
  docker exec mosaic-server cat /tmp/stun.log > "${LOG_DIR}/${scenario}-stun-server.log" 2>&1 || true
  grep -h -E "NATTEST (RESULT|.* path moved)" "${LOG_DIR}/${scenario}-a.log" "${LOG_DIR}/${scenario}-b.log" || true
  if [ "${status_a}" -eq 0 ] && [ "${status_b}" -eq 0 ]; then
    echo "SCENARIO ${scenario}: PASS"
    return 0
  fi
  echo "SCENARIO ${scenario}: FAIL (a=${status_a} b=${status_b}), logs in ${LOG_DIR}"
  return 1
}

scenario() {
  local name="$1"
  echo ""
  echo "=== ${name} ==="
  case "${name}" in
    symmetric-udp-relay)       # both behind symmetric NAT, punching can't work
      setup symmetric symmetric; probe; run_peers "${name}" "UDP relay" on ;;
    symmetric-turn-blocked)    # same, but UDP to the relay is firewalled on b's side
      setup symmetric symmetric; block_turn_at_b; run_peers "${name}" "TCP relay" on ;;
    symmetric-tcp-only)        # no UDP relay configured, the old setup
      setup symmetric symmetric; run_peers "${name}" "TCP relay" off ;;
    cone-direct)               # port-preserving NAT on both sides, punching should win
      setup cone cone; probe; run_peers "${name}" "direct" on ;;
    one-side-symmetric-direct) # symmetric NAT against a public peer, punching should win
      setup symmetric public; run_peers "${name}" "direct" on ;;
    relay-then-promote)        # direct blocked for the first 35s, then the relay should hand back to direct
      setup symmetric public; block_direct_for 35; run_peers "${name}" "direct" on ;;
    *) echo "unknown scenario ${name}"; return 2 ;;
  esac
}

if [ "${NATSIM_KEEP:-0}" != 1 ]; then trap teardown EXIT; fi
build
SCENARIOS=("$@")
if [ ${#SCENARIOS[@]} -eq 0 ]; then
  SCENARIOS=(symmetric-udp-relay symmetric-turn-blocked symmetric-tcp-only cone-direct one-side-symmetric-direct relay-then-promote)
fi
failures=0
for name in "${SCENARIOS[@]}"; do
  scenario "${name}" || failures=$((failures + 1))
done
echo ""
echo "${failures} scenario(s) failed"
exit "${failures}"
