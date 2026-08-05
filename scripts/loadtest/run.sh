#!/usr/bin/env bash
# Local noisy-neighbor / load demo on the in-memory store (no Postgres needed).
# Stands up mock-receiver + both services, registers N normal customers plus a
# noisy neighbor via the UI, then runs loadgen and prints the fairness verdict.
#
#   ./scripts/loadtest/run.sh [N_NORMAL] [NOISY_COUNT] [NORMAL_COUNT] [MODE]
#
# MODE: noisy (default, volume flood) | slow-neighbor (noisy endpoint is slow) | uniform
set -u
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
WORK="$(mktemp -d)"
N_NORMAL="${1:-6}"; NOISY_COUNT="${2:-2000}"; NORMAL_COUNT="${3:-25}"; MODE="${4:-noisy}"
NOISY_ID="noisy"; EVT="order.created"
cleanup(){ kill "${RECV_PID:-}" "${CS_PID:-}" "${EH_PID:-}" 2>/dev/null; rm -rf "$WORK"; }
trap cleanup EXIT

echo "building..."
( cd "$ROOT/mock-receiver"    && go build -o "$WORK/mock" ./ ) || exit 1
( cd "$ROOT/customer-service" && go build -o "$WORK/cs" ./cmd/customerservice ) || exit 1
( cd "$ROOT/event-handler"    && go build -o "$WORK/eh" ./cmd/eventhandler ) || exit 1

MOCK_ADDR=:9099 SLOW_MS=1500 "$WORK/mock" >"$WORK/mock.log" 2>&1 & RECV_PID=$!
STORE=memory CS_ADDR=:8080 EVENT_HANDLER_URL=http://localhost:8090 SESSION_SECRET=dev \
  ALLOW_SELF_REGISTER=true "$WORK/cs" >"$WORK/cs.log" 2>&1 & CS_PID=$!
STORE=memory EH_ADDR=:8090 CUSTOMER_SERVICE_URL=http://localhost:8080 \
  EH_WORKERS=5 EH_CONFIG_REFRESH=1s "$WORK/eh" >"$WORK/eh.log" 2>&1 & EH_PID=$!

curl -s --retry 40 --retry-connrefused --retry-delay 0 http://localhost:8090/healthz >/dev/null
curl -s --retry 40 --retry-connrefused --retry-delay 0 http://localhost:8080/login   >/dev/null
echo "services up; registering $N_NORMAL normal customers + noisy neighbor ($MODE)"

# register one customer with an endpoint via the UI (login self-registers)
register(){ # $1=id  $2=path
  local jar="$WORK/jar.$1"
  curl -s -c "$jar" -o /dev/null --data "customer_id=$1&password=pw" http://localhost:8080/login
  curl -s -b "$jar" -o /dev/null \
    --data "event_type=$EVT" --data "subscribed=on" --data "deliver=on" \
    --data-urlencode "url=http://localhost:9099$2?c=$1" \
    http://localhost:8080/endpoints
}
for i in $(seq 0 $((N_NORMAL-1))); do register "$(printf 'cust-%03d' "$i")" "/ok"; done
if [ "$MODE" = "slow-neighbor" ]; then register "$NOISY_ID" "/slow?ms=1500"; else register "$NOISY_ID" "/ok"; fi

# confirm all N+1 customers landed in the customer-service before we publish...
want=$((N_NORMAL+1))
for i in $(seq 1 20); do
  got=$(curl -s http://localhost:8080/api/config | grep -oE '"id":"[^"]*"' | wc -l)
  [ "$got" -ge "$want" ] && break; sleep 0.2
done
echo "customer-service reports $got/$want customers configured"
# ...then let the event-handler pull that config (refresh 1s) before publishing,
# so nothing is dropped by late (delivery-time) filtering.
echo "waiting for event-handler to pull config..."; sleep 3

echo "running loadgen (mode=$MODE, noisy=$NOISY_COUNT, normal=$NORMAL_COUNT each)..."
( cd "$ROOT/loadgen" && go run . \
    -mode "$MODE" \
    -event-handler-url http://localhost:8090 \
    -mock-url http://localhost:9099 \
    -customers "$N_NORMAL" -noisy-id "$NOISY_ID" -event-type "$EVT" \
    -noisy-count "$NOISY_COUNT" -normal-count "$NORMAL_COUNT" \
    -concurrency 32 -timeout 60s )
