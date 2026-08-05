# CONTRACT — Webhook Delivery Service (frozen integration backbone)

This is the **frozen** interface contract between the two modules. Builder
sub-agents transcribe it; they do not redesign it. Source of truth for *why*:
`PRD.md` + `DECISIONS.md`. Source of truth for *shape*: this file.

Two fully separate Go modules, two Postgres databases, isolated connection
pools (see PRD §4 + the two-DB refinement).

```
customer-service/   module github.com/giantbeaver9/st6-practice/customer-service   :8080   DB webhook_customers
event-handler/      module github.com/giantbeaver9/st6-practice/event-handler      :8090   DB webhook_events
```

Working event set (fixed, 5): `order.created`, `order.fulfilled`,
`order.shipped`, `order.delivered`, `payment.failed`.

---

## A. customer-service — config/subscription store + UI (DB #1)

### A.1 Data model (`webhook_customers`)
- `customers(id TEXT PK, password_hash TEXT, created_at TIMESTAMPTZ)`
- `endpoints(customer_id TEXT, event_type TEXT, subscribed BOOL, url TEXT,
  deliver BOOL, disabled_reason TEXT, updated_at TIMESTAMPTZ,
  PRIMARY KEY (customer_id, event_type))`

One-hot matrix (D-013): up to 5 endpoint rows per customer, each carrying its
own `subscribed` flag + `url` + `deliver` flag.
- `subscribed` = customer wants this event type at all.
- `deliver`    = send-enabled; toggling off pauses without loss (D-006). Auto-
  disable after 5 failures sets `deliver=false` + `disabled_reason`.
- Active delivery target ⟺ `subscribed && deliver && url != ""`.

### A.2 Read-through cache (D-001)
In-memory snapshot of all customers' endpoints, guarded by `sync.RWMutex`.
Reads take RLock; every write refreshes the whole snapshot under Lock, so a
read colliding with a refresh **pauses** briefly (the "slight latency spike, by
design"). Cache carries a monotonically increasing `Version` (int64) bumped on
each refresh.

### A.3 HTTP API (consumed by event-handler) — JSON
- `GET /api/config` → full snapshot from cache:
  ```json
  {"version": 42, "customers": [
    {"id": "acme", "endpoints": [
      {"event_type": "order.created", "subscribed": true,
       "url": "https://acme.example/hooks/created", "deliver": true,
       "disabled_reason": ""}
    ]}
  ]}
  ```
- `POST /api/endpoints/{customerID}/{eventType}/disable`  body `{"reason":"..."}`
  → set `deliver=false`, `disabled_reason=reason`; write DB → refresh cache.
  200 on success. Idempotent.

### A.4 UI (server-rendered html/template, behind a cookie session)
- `GET /login`, `POST /login` (form: `customer_id`, `password`) → signed cookie
  `wds_session`; `POST /logout`. New customers self-register on first login if
  `ALLOW_SELF_REGISTER=true` (default true for the demo).
- `GET /` dashboard: this customer's endpoint matrix; deliver toggles; OFF flag
  + `disabled_reason` surfaced for auto-disabled endpoints.
- `POST /endpoints` (form) upsert one event_type row: subscribed/url/deliver.
- `POST /endpoints/{eventType}/toggle` flip `deliver` (re-enable clears
  `disabled_reason`).
- `GET /events` history: calls event-handler `GET /api/events?customer=<id>`.
- `GET /events/{eventID}` drill-down: calls event-handler `GET /api/events/{id}`.
- `POST /publish` demo helper: forwards to event-handler `POST /publish` with the
  session's customer_id.

### A.5 Config (env)
`CS_ADDR` (:8080), `DATABASE_URL` (webhook_customers), `STORE` (postgres|memory),
`EVENT_HANDLER_URL` (http://localhost:8090), `SESSION_SECRET`,
`ALLOW_SELF_REGISTER` (true), `DEMO_PASSWORD` unused (per-customer passwords).

---

## B. event-handler — ingest/route/deliver + event log (DB #2)

### B.1 Data model (`webhook_events`)
- `events(id TEXT PK, customer_id TEXT, event_type TEXT, payload JSONB,
  status TEXT, created_at TIMESTAMPTZ, updated_at TIMESTAMPTZ)`
  - `id` = idempotency key (D-007). `status ∈ {pending, delivered, suspended,
    filtered}`.
- `attempts(id BIGSERIAL PK, event_id TEXT, attempt_no INT, success BOOL,
  status_code INT, response_snippet TEXT, error TEXT, at TIMESTAMPTZ)`

### B.2 HTTP API — JSON
- `POST /publish` body:
  ```json
  {"customer_id":"acme","event_type":"order.created",
   "payload":{"any":"json"},"idempotency_key":"optional"}
  ```
  → durable-write event (`status=pending`) then enqueue. If `idempotency_key`
  already present → **no re-enqueue**, return existing. Response:
  `{"event_id":"...","deduped":false}`. If key omitted, server generates a UUID.
- `GET /api/events?customer=<id>&limit=50` → list, newest first:
  `{"events":[{"id","customer_id","event_type","status","created_at",
   "attempt_count","last_status_code","last_error"}]}`
- `GET /api/events/{id}` → detail:
  `{"event":{...}, "attempts":[{attempt_no,success,status_code,
   response_snippet,error,at}], "outstanding_reason":"..."}`
  `outstanding_reason` derived: delivered→"", suspended→"auto-disabled after N
  failed attempts", pending→"queued / retrying", filtered→"not subscribed".
- `GET /healthz` → 200.

### B.3 Delivery engine (PRD §4.2 + §7, DECISIONS D-003..D-012)
- **Router / array-of-queues**: `map[customerID]*Queue` + ordered `[]customerID`
  (the round-robin fairness iterator). Enqueue appends (FIFO); a new customer
  appends a queue; an empty queue is kept, never deleted.
- **Scheduler + N workers**: round-robin the ordered customer list; each `Queue`
  has a `sync.Mutex`; use `TryLock` — a locked queue is **skipped, never
  stolen** (≤1 worker per queue → per-customer ordering + noisy-neighbor
  fairness). `EH_WORKERS` (default 5).
- **Deliver head** (config from the local snapshot, filtered *late*, D-009):
  - not `subscribed` → dequeue silently, set event `status=filtered`, move on.
  - `subscribed && !deliver` → **keep at head** (no dequeue), release, move on.
  - `subscribed && deliver && url` → POST payload to `url` with headers
    `X-Event-Id`, `X-Idempotency-Key`, `X-Event-Type`, `Content-Type: application/json`.
    - 2xx → record success attempt, `status=delivered`, dequeue.
    - else → record failed attempt; retry inline with bounded backoff, **max 5
      attempts**, sleeping between (worker holds the mutex through the window —
      P-001, accepted). Each failure increments `attempt_no` in DB. After the
      5th: `status=suspended`, **keep at head** (no loss), call customer-service
      `.../disable` AND mark deliver=false in the local snapshot immediately,
      release.
- **Backoff schedule**: default `3s,10s,30s,1m,2m`; override `EH_BACKOFF`
  (comma list of Go durations). Tests inject a fast schedule.
- **Config refresh (end-of-pass cache read, PRD stage E)**: poll customer-service
  `GET /api/config` every `EH_CONFIG_REFRESH` (default 5s) into the local
  snapshot; a fetch failure keeps the last-good snapshot (never blocks delivery).

### B.4 Config (env)
`EH_ADDR` (:8090), `DATABASE_URL` (webhook_events), `STORE` (postgres|memory),
`CUSTOMER_SERVICE_URL` (http://localhost:8080), `EH_WORKERS` (5),
`EH_BACKOFF` (3s,10s,30s,1m,2m), `EH_CONFIG_REFRESH` (5s).

---

## C. Cross-cutting invariants
- Never lose an event: durable DB write precedes enqueue; failures keep the item.
- Never send twice from our side: idempotency key = events PK; dedupe on ingest.
- Per-customer FIFO ordering; no customer gets >1 worker at a time.
- Filtering is late (delivery-time) so subscription changes take effect on the
  next config refresh.
- `STORE=memory` is a dev/test backend so the whole slice runs without Postgres;
  `STORE=postgres` (pgx/v5 `pgxpool`) is the production path and the two pools
  are independent (each module → its own DB).
