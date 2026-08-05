#!/usr/bin/env bash
# Run a named test scenario against a DEPLOYED stack (Railway, or any hosted
# deploy). Nothing is started locally — you point at the three public URLs and
# this seeds customers via the customer-service UI, fires load at the
# event-handler, and reads results from the mock receiver.
#
# Required env (public service URLs, no trailing slash):
#   CS_URL    customer-service   e.g. https://customer-service-prod.up.railway.app
#   EH_URL    event-handler      e.g. https://event-handler-prod.up.railway.app
#   MOCK_URL  mock-receiver      e.g. https://mock-receiver-prod.up.railway.app
#
# Usage:
#   CS_URL=... EH_URL=... MOCK_URL=... ./scripts/scenarios/run.sh <scenario> [N] [REFRESH_WAIT]
#
# Scenarios (what each proves):
#   baseline          all 200, uniform load           -> everything delivers, throughput baseline
#   noisy-volume      1 customer floods, rest normal   -> volume fairness (flood can't starve the rest)
#   slow-neighbor     noisy endpoint is /slow          -> a slow endpoint ties up only its own worker
#   failing-neighbor  noisy endpoint is /err (500)     -> neighbor backs off + auto-disables; others unaffected
#   flaky             endpoints flap 500/200           -> retries + self-healing recovery
#   mixed             ~30% of normals fail, noisy slow -> realistic blend
set -u
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
SCN="${1:-list}"; N="${2:-20}"; REFRESH_WAIT="${3:-7}"
NOISY=noisy; EVT=order.created

if [ "$SCN" = "list" ] || [ "$SCN" = "-h" ] || [ "$SCN" = "--help" ]; then
  sed -n '2,40p' "$0"; exit 0
fi
: "${CS_URL:?set CS_URL to the customer-service public URL}"
: "${EH_URL:?set EH_URL to the event-handler public URL}"
: "${MOCK_URL:?set MOCK_URL to the mock-receiver public URL}"

JARDIR="$(mktemp -d)"; trap 'rm -rf "$JARDIR"' EXIT

# register a customer via the UI (login self-registers) with an endpoint whose
# URL points at the mock receiver behavior path, tagged with the customer id.
register(){ local id="$1" path="$2" jar="$JARDIR/$1"
  curl -s -c "$jar" -o /dev/null --data "customer_id=$id&password=pw" "$CS_URL/login"
  curl -s -b "$jar" -o /dev/null --data "event_type=$EVT" --data "subscribed=on" --data "deliver=on" \
    --data-urlencode "url=$MOCK_URL$path?c=$id" "$CS_URL/endpoints"
}
seed_normals(){ local path="$1"; for i in $(seq 0 $((N-1))); do register "$(printf 'cust-%03d' "$i")" "$path"; done; }

wait_config(){ # wait until CS lists >= N+1 customers, then let the event-handler pull config
  local want=$((N+1)) got=0
  for _ in $(seq 1 40); do
    got=$(curl -s "$CS_URL/api/config" | grep -oE '"id":"' | wc -l)
    [ "$got" -ge "$want" ] && break; sleep 0.3
  done
  echo "customer-service reports $got/$want customers; waiting ${REFRESH_WAIT}s for the event-handler to pull config..."
  sleep "$REFRESH_WAIT"
}

load(){ # mode noisy_count normal_count
  ( cd "$ROOT/loadgen" && go run . -mode "$1" \
      -event-handler-url "$EH_URL" -mock-url "$MOCK_URL" \
      -customers "$N" -noisy-id "$NOISY" -event-type "$EVT" \
      -noisy-count "$2" -normal-count "$3" -concurrency 32 -timeout 180s )
}

neighbor_status(){ # show whether the noisy neighbor got auto-disabled in the customer-service
  echo "--- noisy neighbor status in customer-service (expect deliver=false after auto-disable) ---"
  # Extract just the noisy customer's object from the (single-line) JSON and
  # pull its deliver flag + disabled_reason. No python needed.
  local block
  block=$(curl -s "$CS_URL/api/config" | grep -oE "\"id\":\"$NOISY\"[^]]*]")
  if [ -z "$block" ]; then echo "  (noisy neighbor not found in config)"; return; fi
  echo "  $NOISY: $(echo "$block" | grep -oE '"deliver":(true|false)|"disabled_reason":"[^"]*"' | tr '\n' ' ')"
}

echo "scenario=$SCN  N=$N  CS=$CS_URL  EH=$EH_URL  MOCK=$MOCK_URL"
case "$SCN" in
  baseline)
    seed_normals /ok;             register "$NOISY" /ok;            wait_config; load uniform 25 25 ;;
  noisy-volume)
    seed_normals /ok;             register "$NOISY" /ok;            wait_config; load noisy 5000 25 ;;
  slow-neighbor)
    seed_normals /ok;             register "$NOISY" "/slow?ms=2000"; wait_config; load slow-neighbor 300 25; neighbor_status ;;
  failing-neighbor)
    seed_normals /ok;             register "$NOISY" /err;           wait_config; load noisy 300 25; neighbor_status ;;
  flaky)
    seed_normals /flaky;          register "$NOISY" /flaky;         wait_config; load noisy 300 25 ;;
  mixed)
    for i in $(seq 0 $((N-1))); do id=$(printf 'cust-%03d' "$i")
      if [ $(( i % 10 )) -lt 3 ]; then register "$id" /err; else register "$id" /ok; fi
    done
    register "$NOISY" "/slow?ms=2000"; wait_config; load noisy 500 25; neighbor_status ;;
  *)
    echo "unknown scenario '$SCN'. Try: baseline noisy-volume slow-neighbor failing-neighbor flaky mixed"; exit 1 ;;
esac
