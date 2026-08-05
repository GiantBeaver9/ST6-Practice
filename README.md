# Webhook Delivery Service (ST6 Project 1)

Reliably delivers webhooks to customers' HTTP endpoints despite unreliable
receivers, makes every delivery observable, and stays fair under load. Full
rationale in [`docs/PRD.md`](docs/PRD.md) and [`docs/DECISIONS.md`](docs/DECISIONS.md);
the frozen interface contract is [`docs/CONTRACT.md`](docs/CONTRACT.md).

## Architecture — two modules, two databases, isolated pools

```
                 ┌───────────────────────────┐         ┌───────────────────────────┐
   browser ────► │  customer-service  :8080  │         │   event-handler   :8090   │
   (UI, login)   │  ─ server-rendered UI     │         │  ─ POST /publish (ingest) │
                 │  ─ endpoint matrix (DB #1)│         │  ─ array-of-queues        │
                 │  ─ read-through cache     │◄────────┤  ─ N workers, 1 per queue │
                 │  ─ GET /api/config ───────┼─ pull ─►│  ─ backoff ×5, auto-disable│
                 │                           │  config │  ─ event log (DB #2)      │
                 │  history/drill-down ◄─────┼─────────┤  ─ GET /api/events        │
                 └───────────┬───────────────┘         └───────────┬───────────────┘
                             │ pgxpool A                           │ pgxpool B
                        ┌────▼─────────┐                     ┌──────▼───────┐
                        │ webhook_     │                     │ webhook_     │
                        │ customers    │                     │ events       │
                        └──────────────┘                     └──────────────┘
```

Two **fully separate Go modules**, each owning its **own Postgres database** with
its **own connection pool**. This is deliberate: the event-handler's high-volume
attempt writes can never exhaust the pool that serves the customer UI and config
API. One noisy API with one worker does not diminish the other's connection
slots.

- **`customer-service/`** — the "customer service side". Owns config/subscriptions
  (the one-hot event→URL matrix), the read-through cache (pause-on-refresh,
  D-001), the server-rendered UI (register endpoints, browse history, drill into
  failures), and the `/api/config` snapshot the event-handler pulls.
- **`event-handler/`** — the "bigger event handler". Ingests events durably
  (idempotency key = primary key), routes by customer into an array of queues,
  and delivers with one worker per queue (per-customer FIFO ordering +
  noisy-neighbor fairness), bounded exponential backoff, and no-loss
  auto-disable. Owns the event log and serves delivery history.

## Run it

### Option A — full stack with Postgres (recommended)

```bash
docker compose -f deploy/docker-compose.yml up --build
```

Brings up **two independent Postgres instances** (one per area — mirrors the
Railway topology), the customer-service on **http://localhost:8080**, the
event-handler on **http://localhost:8090**, and a mock receiver on
**http://localhost:9099** for load testing.

### Option B — no database, in-memory store (quick demo / tests)

Each service supports `STORE=memory`, a dev/test backend so the whole slice runs
without Postgres (the Postgres path stays the production one):

```bash
# terminal 1 — event handler
cd event-handler
STORE=memory EH_ADDR=:8090 CUSTOMER_SERVICE_URL=http://localhost:8080 go run ./cmd/eventhandler

# terminal 2 — customer service
cd customer-service
STORE=memory CS_ADDR=:8080 EVENT_HANDLER_URL=http://localhost:8090 \
  SESSION_SECRET=dev go run ./cmd/customerservice
```

Then open http://localhost:8080, register (self-register is on for the demo),
add an endpoint URL for an event type, and publish a test event.

## Demo flow

1. **Register** — log in at `/`, set a URL + subscribe for e.g. `order.created`.
2. **Publish** — from the UI (or `POST :8090/publish`) send an `order.created`.
3. **Deliver** — the event-handler POSTs it to your URL; a 2xx marks it
   delivered, a failure retries with backoff `3s→10s→30s→1m→2m` and, after 5
   failures, auto-disables that endpoint (no event lost) and surfaces an OFF flag
   in the UI.
4. **Observe** — `/events` lists delivery history; click an event to see every
   attempt, the response it got, and why it's still outstanding.

## Configuration (env)

**customer-service:** `CS_ADDR` (`:8080`), `STORE` (`postgres`|`memory`),
`DATABASE_URL`, `EVENT_HANDLER_URL`, `SESSION_SECRET`, `ALLOW_SELF_REGISTER`.

**event-handler:** `EH_ADDR` (`:8090`), `STORE` (`postgres`|`memory`),
`DATABASE_URL`, `CUSTOMER_SERVICE_URL`, `EH_WORKERS` (`5`), `EH_BACKOFF`
(`3s,10s,30s,1m,2m`), `EH_CONFIG_REFRESH` (`5s`).

## Test

```bash
(cd event-handler && go test ./...)
(cd customer-service && go test ./...)
```

End-to-end (spins up both services + a local receiver on the in-memory store and
drives register → publish → deliver → idempotency → failure → auto-disable):

```bash
./scripts/smoketest/run.sh
```

## Layout

```
customer-service/   module 1 — config store, cache, UI, /api/config     (DB #1)
event-handler/      module 2 — ingest, queues, delivery, event log      (DB #2)
deploy/             docker-compose + DB init
docs/               PRD.md, DECISIONS.md, CONTRACT.md
```
