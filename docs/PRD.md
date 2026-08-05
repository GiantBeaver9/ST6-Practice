# PRD — Webhook Delivery Service (ST6 Project 1)

## 1. Overview & Problem Statement

We send events (e.g. `order.created`, `payment.failed`) to customers' HTTP
endpoints. Today, deliveries are unreliable: when a customer's endpoint has an
outage, they lose events. This service delivers webhooks **reliably** despite
unreliable receivers, makes delivery **observable**, and stays **responsive
under load** without letting one misbehaving receiver or one noisy customer
degrade everyone else.

### Verbatim brief (source of truth)

> **Scenario.** Your company sends events (e.g. `order.created`,
> `payment.failed`) to customers' HTTP endpoints. Customers complain that
> deliveries are unreliable, and that when their endpoint has an outage they
> lose events. Build the service that reliably delivers these webhooks.
>
> **Requirements.**
> - An API to register endpoints (URL + which event types they want) and to publish an event.
> - Deliver each event to all matching endpoints over HTTP.
> - Deliver reliably despite unreliable receivers, with sensible error recovery — endpoints will be down, slow, or failing, and events shouldn't be lost.
> - Be robust to the same event reaching a receiver more than once.
> - Customers should be able to understand what happened to their events.
> - Stay responsive under load and when individual receivers misbehave.
> - A clean, usable UI to register endpoints, browse an event's delivery history, and drill into a failed delivery — its attempts, the response it got, and why it's still outstanding.
>
> **Stretch goals.**
> - Guarantee per-endpoint ordering without head-of-line blocking across endpoints, demonstrated under load; then allow replay of past events after a chosen point without duplicates or disturbing live delivery.
> - Noisy-neighbor fairness (no single customer starves the rest); automatic backoff of a failing endpoint with self-healing recovery and no dropped events; shown under a noisy-neighbor load test.

## 2. Actors / Users

- **Customer** — a **business that uses our service**. This is *not* the
  furthest downstream end user. Customers register endpoints and choose which
  event types they receive. Routing and fairness are keyed on **customer ID**.
- **Receiver** — the customer's HTTP endpoint that consumes a webhook. May be
  down, slow, or failing at any time.
- **Operator / us** — runs the delivery service.

## 3. Goals & Non-Goals

### Goals
- Register endpoints (URL + event types) and publish events via an API.
- Deliver every matching event over HTTP, reliably, with sensible recovery.
- Never lose events, even across multi-attempt failures and receiver outages.
- Be duplicate-safe on our side (never send the same event twice).
- Make delivery fully observable: history, attempts, responses, current state.
- Stay responsive under load and when individual receivers misbehave.
- Provide a usable UI for registration, history browsing, and failure drill-down.

### Non-Goals (this build)
- **Load-test harness / demonstration** — the noisy-neighbor "test bomb"
  (bursting events across ~30 customers) is external and out of scope. The
  architecture is built to *exhibit* the ordering and fairness properties when
  such a test is run.
- **Replay-after-a-point** — consciously deferred; the seam is built (see §8).
- **UI polish** — the UI must be usable and functional; visual refinement is
  not a priority. Value is in the architecture, not aesthetics.

## 4. System Architecture

Two cooperating pieces: a standalone **data service** (Service 1) that owns the
database and serves a cache, and the **main program** (Go) that ingests, routes,
and delivers.

```
════════════════════════════════════════════════════════════════════════════
 WEBHOOK DELIVERY SERVICE — ARCHITECTURE / DATA FLOW
════════════════════════════════════════════════════════════════════════════

┌───────────────────────────────────────────────────────────────────────────┐
│  SERVICE 1 — DATA SERVICE  (standalone unit of use)                        │
│   ┌──────────────┐   reused, never-closed    ┌────────────────────────┐   │
│   │  SQL DB      │◄──────pool────────────────►│  Cache (in-memory)     │   │
│   │ (system of   │   (API SQL conn is NEVER   │  = fast read copy of DB│   │
│   │  record)     │    the point of failure)   │                        │   │
│   └──────┬───────┘                             └───────────┬────────────┘   │
│          │  on CONFIG change → push to loop (not per write)│  exposes       │
│          │  active queue rereads; empty queue skips reread │  endpoint      │
│          │  ↳ collision = slight latency spike (BY DESIGN) │                │
└──────────┼────────────────────────────────────────────────┼───────────────┘
           │ system of record for events + attempts          │ cache reads
           ▼                                                 ▼
┌───────────────────────────────────────────────────────────────────────────┐
│  MAIN PROGRAM  (Go)                                                        │
│  (A) INGEST                                                               │
│    incoming event {order.created | order.fulfilled | order.shipped |      │
│                    order.delivered | payment.failed}                      │
│        ├─► write durable COPY to DB                                       │
│        └─► client IDEMPOTENCY KEY (dedup) + per-stream SEQUENCE (ordering)│
│        ▼                                                                  │
│  (B) ROUTE by customerID  (customer = business using us, not end user)    │
│        ▼                                                                  │
│   ARRAY OF QUEUES   ← outer array = FAIRNESS ITERATOR (round-robin)        │
│   ┌─────┬─────┬─────┬─────┬─────┐                                          │
│   │ C1  │ C2  │ C3  │ C4  │ ... │  new customer → APPEND queue             │
│   │[·]  │[ ]  │[··] │[·]  │     │  empty queue → KEPT (no delete/churn)    │
│   └─────┴─────┴─────┴─────┴─────┘                                          │
│        ▼                                                                  │
│  (C) WORKER DISPATCH   Go channel → N worker routines                     │
│        for each queue in array:                                           │
│          ├─ already MUTEXED? ─► SKIP (never steal/reassign)               │
│          └─ not empty? ─► MUTEX ─► read HEAD (no dequeue yet)             │
│        ▼                                                                  │
│  (D) DELIVER  (per head item)                                             │
│        read event type; check vs customer's acceptedEventTypes (cache)    │
│          ├─ NOT accepted ─► DEQUEUE silently ─► read next (fairness)      │
│          └─ accepted ─► POST each ENABLED area URL (timeout 5s→10s→10s)    │
│                 ├─ 2xx ─► DEQUEUE ─► release MUTEX                        │
│                 ├─ 4xx ─► RETRYABLE (not-stood-up / misconfig, any side)  │
│                 ├─ 5xx ─► non-transient: STOP + DEAD-LETTER (kept in DB)  │
│                 └─ TIMEOUT ─► failure; 8 total ─► REMOVE area (DB safe)   │
│              on retry ─► re-arm in-mem SKIP counter (10→50→100→1000)      │
│                        worker PEEKS, decrements, MOVES ON — never sleeps  │
│                        skips burn over the loop = free backoff + jitter   │
│              ~10 fails ─► COLD: write next_try_at (+2h), raise FAILURE    │
│                        keep events (NO loss), surface OFF in dashboard    │
│                        next_try_at fires ─► one probe ─► success = RESET  │
│        ▼                                                                  │
│  (E) END OF PASS                                                          │
│        • persist any FAILURE / cold next_try_at transitions               │
│        • config PUSHED from Service 1 → reread only if queue has work      │
│        • jump to start  ── while(true) ──┐                                │
└──────────────────────────────────────────┼───────────────────────────────┘
                                           │
              ┌────────────────────────────┘
              ▼
┌───────────────────────────────────────────────────────────────────────────┐
│  RECEIVERS (customers' HTTP endpoints)                                     │
│   duplicate suppression = CONSUMER's responsibility (using our idem. key)  │
└───────────────────────────────────────────────────────────────────────────┘
```

### 4.1 Service 1 — Data Service (SQL owner + read-through cache)
- Owns the **SQL database** (system of record) and a **long-lived connection
  pool that is reused, never opened/closed per request** — so the API's SQL
  connection is **never the point of failure**.
- Exposes an **endpoint** consumed by the main program.
- Serves **endpoint configuration** (accepted event types, area URLs, `deliver`
  flags) from an **in-memory cache**. The cache holds **slow-changing config
  only** and is refreshed on a **config change** — not on the high-frequency
  event/attempt writes. On a change, the update is **pushed** to the delivery
  loop; a queue with work rereads on its next pass, an empty queue skips it. Only
  active queues can see a refresh-collision spike — **by design** (rationale in
  `DECISIONS.md`, D-001).

### 4.2 Main Program (Go) — ingest → route → dispatch → deliver
Five stages, run as a continuous `while(true)` loop:

1. **Ingest** — write a durable copy of the event to the DB, then attach an
   **client idempotency key** (publish-side dedup) and a **server per-stream
   sequence** (ordering + replay cursor).
2. **Route** — place the event into its customer's queue, keyed by **customer
   ID**.
3. **Worker dispatch** — a Go channel feeds worker routines that iterate the
   array of queues. Each queue is guarded by a **mutex**; a mutexed queue is
   **skipped, never reassigned**, so at most one worker touches a queue at a
   time (preserves per-customer ordering).
4. **Deliver** — read the head item, check its event type against the
   customer's accepted set (from cache), then POST to **each enabled area URL**
   for that event type. A `2xx` dequeues and releases the mutex. A `4xx` is
   retried (a not-yet-stood-up or misconfigured receiver is common). A `5xx`
   stops and **dead-letters** the item (kept in the DB, surfaced for replay).
   Retries use an **in-memory skip counter** (`10 → 50 → 100 → 1000`): the
   worker peeks, decrements, and moves on — it **never sleeps on backoff**, and
   the skips burning down over the loop supply backoff and jitter for free.
   After ~10 failures the item enters a **cold phase**: a `next_try_at` (+2h) is
   written, the area is auto-disabled (its `failure` flag is raised, distinct
   from a customer `deliver` pause), and when it fires a single probe either
   **resets the ladder** and clears `failure` (auto-recovery) or re-arms the cold
   interval. Nothing is dropped at any stage.
5. **End of pass** — persist any `failure` / `next_try_at` transitions.
   Config changes are **pushed** from Service 1 and reread only by queues that
   have work, so the constant event/attempt write stream never triggers a
   cache refresh.

## 5. Data Model

### 5.1 Event object
- Event type — one of the working set (see §5.3).
- **Client idempotency key** — supplied/derived at ingest; dedups the **publish
  side** (a retried `POST /events` does not create two logical events) and is the
  key handed to receivers for their own dedup.
- **Server per-stream sequence** — a monotonic number per ordered stream; anchors
  **ordering (D-011)** and is the **replay cursor**, so FIFO survives a restart
  (reconstructed from the DB in sequence order).
- **`deliver` boolean** (per area) — controls whether an area is sent to.
  Toggling it stops delivery but **keeps enqueuing** items (non-destructive
  pause). Flows object → DB → cache.
- Endpoint URLs — one per enabled **area** (§5.2) for the event type.

### 5.2 Endpoint model — one-hot event→URL matrix with per-event areas (per customer)
Each customer row uses a **one-hot layout**: per event type, a **flag plus its
own URL**, and each event type fans out across a small fixed set of **areas**
(default `test`, `dev`, `prod`). **Each area has its own URL, its own `deliver`
flag, and its own failure/skip state.** Example (one event type):

| field | value |
|---|---|
| `payment.failed` | `1` |
| `payment.failed.prod_URL` | `https://customer.example/hooks/payment-failed` |
| `payment.failed.prod_deliver` | `1` |
| `payment.failed.dev_URL` | `https://dev.customer.example/hooks/payment-failed` |
| `payment.failed.dev_deliver` | `0` |

Routing reads the **flag + per-area URL/flag** to decide where each event type
goes. Delivery makes **one call per enabled area**, and a dead or disabled area
backs off (or auto-disables) **independently** — one sink's outage never blocks a
healthy sibling. Keeping the flag separate from the URL lets a customer
**register a URL without turning delivery on** — pre-planning an endpoint they
haven't stood up yet without being bombarded. Areas are a **fixed small set** on
the assumption fan-out per event type stays bounded. (Design stance and
alternatives: `DECISIONS.md`, D-013.)

### 5.3 Working event set
The brief doesn't enumerate event types, so this build fixes five examples:
`order.created`, `order.fulfilled`, `order.shipped`, `order.delivered`,
`payment.failed`.

## 6. Functional Requirements → Pipeline Mapping

| Requirement (brief) | Where it's satisfied |
|---|---|
| Register endpoints (URL + event types) | UI/API + one-hot endpoint model (§5.2) |
| Publish an event | Ingest (§4.2 stage 1) |
| Deliver to all matching endpoints over HTTP | Route + deliver (§4.2 stages 2, 4) |
| Reliable delivery, sensible recovery, no loss | Durable DB copy + bounded backoff + keep-on-failure (§7) |
| Robust to duplicate delivery | Client idempotency key (ingest dedup) + receiver dedup (§5.1) |
| Customers understand what happened | DB event log + attempts + dashboard drill-down (§7) |
| Responsive under load / misbehaving receivers | One-worker-per-queue + non-blocking skip-count backoff + horizontal scaling |
| UI (register / history / drill-down) | §8 |

## 7. Delivery, Retry & Recovery Behavior

- **Delivery-time filtering.** An event whose type is not in the customer's
  accepted set is **dequeued silently** and the loop moves on. Filtering happens
  at delivery time (via the cache), enabling **near-real-time** changes to a
  customer's subscription — a change takes effect on the **next pass**, with no
  multi-minute propagation and no code changes (`DECISIONS.md`, D-009).
- **Success.** Any HTTP `2xx` dequeues the item and releases the queue mutex.
  (Note: "delivered" is inferred from the positive return — see `DECISIONS.md`,
  P-004.)
- **Timeout.** Each POST times out at **5s (attempt 1), then 10s (leveling off)** —
  enough headroom for a slow receiver without letting one hold up its worker (the
  queue mutex is held only for the in-flight call, so the timeout is the ceiling
  on per-endpoint occupancy). A timeout is a failure; **8 timeouts** for an area
  **removes that area from active delivery** (the customer's queue keeps serving
  healthy areas) — events stay durable in the DB and redeliver via the cold path,
  so nothing is lost (`DECISIONS.md`, D-015).
- **Response-code policy.** `4xx` is **retried** — a not-yet-stood-up or
  misconfigured receiver is common and clears on its own. `5xx` is treated as
  **non-transient**: we stop and **dead-letter** the item (kept durably in the
  DB, surfaced for replay) rather than re-sending an identical payload into a
  receiver that is erroring on it.
- **Retry (hot phase).** Backoff is a **per-area in-memory skip counter**, re-armed
  on each failure to an escalating value (`10 → 50 → 100 → 1000`). A worker only
  attempts an area at `0`; otherwise it **decrements and moves on immediately** —
  it never sleeps and never parks the queue through a backoff window. The skips
  burning down over the loop supply **backoff and jitter for free**, with no
  per-attempt DB write and no timer subsystem.
- **Escalation (cold phase).** After ~10 failures the item is already hours of
  accumulated backoff deep and hot-spinning only grows the backlog. At that point
  a single **`next_try_at`** (e.g. +2h) is written, the area is **auto-disabled**
  by raising its **`failure`** flag (distinct from a customer `deliver=false`
  pause — D-006), surfaced in the dashboard. Events are **kept in place** — no
  loss.
- **Recovery (self-heal).** When `next_try_at` fires, one probe is sent — a
  re-attempt of the pending head, not a synthetic ping. Success **clears the
  `failure` flag**, resets the ladder, and resumes draining (**staggered**, not
  blasted); failure re-arms another 2h interval. The probe only ever recovers a
  **`failure`**-disabled area; an endpoint a customer paused (`deliver=false`)
  stays off until the customer re-enables. There is **no hard give-up** — the 2h
  probe repeats until the endpoint recovers or the customer removes it, so events
  are never dropped in the meantime.
- **Per-endpoint tuning (extensibility).** The skip ladder and cold interval are
  per-area tunable; the escalation shape stays service-controlled.

## 8. UI Scope

A usable web UI, behind login, that lets customers (every read scoped to the
authenticated **root customer ID** — see §10):
- Register / edit endpoints (per-area URLs) and their accepted event types
  (takes effect near-real-time via the pushed config reread).
- Toggle `deliver` on/off per **area** (the customer pause). A **`failure`**
  auto-disable is shown separately as an OFF-because-failing indicator; it clears
  itself on self-heal, and the customer can also re-enable early.
- Browse an event's **delivery history**.
- Drill into a **failed delivery**: its attempts, the response it got, and why
  it's still outstanding (read from the DB event log).

UI polish is explicitly deprioritized; functionality is what matters.

## 9. Stretch-Goal Disposition

| Stretch property | Status |
|---|---|
| Per-queue ordering (arrival order) | **In** — FIFO enqueue + one worker per queue |
| One slow endpoint doesn't delay others | **In** — a slow endpoint ties up only its own worker |
| Noisy-neighbor fairness | **In** — no customer ever gets more than one worker |
| Auto-backoff + self-healing recovery, no drops | **In** — skip-count hot phase → cold `next_try_at` probe that auto-clears the `failure` flag on recovery; customer pauses untouched; no drops |
| Replay after a chosen point | **Deferred (path named)** — event log is viewable now; redelivery = a manual service reading sequence A→X from the DB, re-injected through the single consumer (chronological, no reorder). Held back on DB-pool load (P-003) + unknown usage shape — see `DECISIONS.md` |
| Load-test demonstrations | **Out of scope** — external test harness |

Rationale for the conscious cuts is recorded in `DECISIONS.md`.

## 10. Security (fast pass)

Security was not a top priority in the brief; this is a deliberate fast pass —
one property designed in, two consciously deferred with their seams
(`DECISIONS.md`, D-017).

- **Tenant isolation (designed in).** Every event and row is keyed by a **root
  customer ID** — the same spine that drives routing and fairness. The API/UI
  **scope every read to the authenticated customer's ID**, so no customer can see
  another's endpoints, events, or history.
- **SSRF (deferred, seam noted).** Outbound POSTs go to customer-controlled URLs;
  an **egress guard** (block loopback / link-local / internal ranges) sits at the
  **delivery boundary** — one validation layer, no pipeline change.
- **Payload signing / HMAC (deferred, seam noted).** A **per-payload signature
  header** at the same delivery seam lets receivers verify authenticity and trust
  the idempotency key.
- **Why deferred.** The real question is whether to harden **in-process** or
  **partition into per-customer apps** — which would hand us isolation and much of
  the SSRF/tenancy boundary for free. That call deserves **trial-by-fire load
  data** before we invest; over-engineering an in-process layer a partition may
  render moot is the wrong order.
