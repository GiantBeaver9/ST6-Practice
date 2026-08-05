#!/usr/bin/env bash
# Portable end-to-end smoke test of the webhook delivery slice, using the
# in-memory store (no Postgres required). Builds both services + a local
# receiver, then drives: register endpoint -> publish -> deliver -> idempotency
# dedupe -> failure -> bounded backoff -> auto-disable -> history drill-down.
#
#   ./scripts/smoketest/run.sh
#
# Exits non-zero if any assertion fails.
set -u
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
WORK="$(mktemp -d)"
PASS=0; FAIL=0
say(){ echo "$@"; }
ok(){ PASS=$((PASS+1)); say "PASS: $1"; }
no(){ FAIL=$((FAIL+1)); say "FAIL: $1"; }
cleanup(){ kill "${RECV_PID:-}" "${CS_PID:-}" "${EH_PID:-}" 2>/dev/null; rm -rf "$WORK"; }
trap cleanup EXIT

( cd "$ROOT/event-handler"   && go build -o "$WORK/eh" ./cmd/eventhandler )       || { say "build eh FAILED"; exit 1; }
( cd "$ROOT/customer-service" && go build -o "$WORK/cs" ./cmd/customerservice )    || { say "build cs FAILED"; exit 1; }
( cd "$HERE" && go build -o "$WORK/receiver" receiver.go )                         || { say "build receiver FAILED"; exit 1; }
say "built all three binaries"

export RECEIVER_ADDR=:9099 RECEIVER_LOG="$WORK/receiver.log"
"$WORK/receiver" >"$WORK/receiver.out" 2>&1 & RECV_PID=$!
STORE=memory CS_ADDR=:8080 EVENT_HANDLER_URL=http://localhost:8090 SESSION_SECRET=dev \
  ALLOW_SELF_REGISTER=true "$WORK/cs" >"$WORK/cs.log" 2>&1 & CS_PID=$!
STORE=memory EH_ADDR=:8090 CUSTOMER_SERVICE_URL=http://localhost:8080 \
  EH_WORKERS=5 EH_BACKOFF=400ms,400ms,400ms,400ms,400ms EH_CONFIG_REFRESH=1s \
  "$WORK/eh" >"$WORK/eh.log" 2>&1 & EH_PID=$!

curl -s --retry 40 --retry-connrefused --retry-delay 0 http://localhost:8090/healthz >/dev/null \
  && ok "event-handler up" || no "event-handler never came up"
curl -s --retry 40 --retry-connrefused --retry-delay 0 http://localhost:8080/login >/dev/null \
  && ok "customer-service up" || no "customer-service never came up"

JAR="$WORK/jar"
curl -s -c "$JAR" -b "$JAR" -o /dev/null --data "customer_id=acme&password=pw" http://localhost:8080/login
curl -s -b "$JAR" -o /dev/null --data "event_type=order.created&subscribed=on&deliver=on&url=http://localhost:9099/ok"   http://localhost:8080/endpoints
curl -s -b "$JAR" -o /dev/null --data "event_type=order.shipped&subscribed=on&deliver=on&url=http://localhost:9099/fail" http://localhost:8080/endpoints
curl -s http://localhost:8080/api/config | grep -q '"order.created"' && ok "config API lists endpoint" || no "config API missing endpoint"

sleep 2.5  # let the event-handler pull config (refresh interval 1s)

# success path
EID1=$(curl -s --data '{"customer_id":"acme","event_type":"order.created","payload":{"n":1}}' http://localhost:8090/publish | grep -oE '"event_id":"[^"]*"' | head -1 | cut -d'"' -f4)
for i in $(seq 1 30); do
  S=$(curl -s "http://localhost:8090/api/events/$EID1" | grep -oE '"status":"[^"]*"' | head -1 | cut -d'"' -f4)
  [ "$S" = "delivered" ] && break; sleep 0.3
done
[ "$S" = "delivered" ] && ok "order.created delivered" || no "order.created not delivered (status=$S)"
grep -q "OK#" "$WORK/receiver.log" && ok "receiver received the webhook" || no "receiver got no webhook"

# idempotency
curl -s --data '{"customer_id":"acme","event_type":"order.created","payload":{},"idempotency_key":"dup1"}' http://localhost:8090/publish >/dev/null
RD=$(curl -s --data '{"customer_id":"acme","event_type":"order.created","payload":{},"idempotency_key":"dup1"}' http://localhost:8090/publish)
echo "$RD" | grep -q '"deduped":true' && ok "duplicate idempotency_key deduped" || no "idempotency not deduped: $RD"

# failure -> auto-disable
EID2=$(curl -s --data '{"customer_id":"acme","event_type":"order.shipped","payload":{"n":2}}' http://localhost:8090/publish | grep -oE '"event_id":"[^"]*"' | head -1 | cut -d'"' -f4)
for i in $(seq 1 40); do
  S=$(curl -s "http://localhost:8090/api/events/$EID2" | grep -oE '"status":"[^"]*"' | head -1 | cut -d'"' -f4)
  [ "$S" = "suspended" ] && break; sleep 0.3
done
[ "$S" = "suspended" ] && ok "order.shipped auto-suspended (no loss)" || no "order.shipped not suspended (status=$S)"
NATT=$(curl -s "http://localhost:8090/api/events/$EID2" | grep -oE '"attempt_no":[0-9]+' | wc -l)
[ "$NATT" -ge 5 ] && ok "5 attempts recorded (got $NATT)" || no "expected >=5 attempts, got $NATT"
sleep 1.5
curl -s http://localhost:8080/api/config | grep -oE '"order.shipped"[^}]*"deliver":false' >/dev/null \
  && ok "auto-disable propagated to customer-service" || no "auto-disable not reflected in config API"

echo; echo "SUMMARY: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
