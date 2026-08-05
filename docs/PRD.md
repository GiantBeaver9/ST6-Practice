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
│          │  on every DB write → refresh cache             │  exposes       │
│          │  (requests PAUSE during refresh, then resume)  │  endpoint      │
│          │  ↳ collision = slight latency spike (BY DESIGN)│                │
└──────────┼────────────────────────────────────────────────┼───────────────┘
           │ system of record for events + attempts          │ cache reads
           ▼                                                 ▼
┌───────────────────────────────────────────────────────────────────────────┐
│  MAIN PROGRAM  (Go)                                                        │
│  (A) INGEST                                                               │
│    incoming event {order.created | order.fulfilled | order.shipped |      │
│                    order.delivered | payment.failed}                      │
│        ├─► write durable COPY to DB                                       │
│        └─► attach IDEMPOTENCY KEY  (= DB primary key, 1:1 map → no resend)│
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
│          └─ accepted ─► POST to endpoint URL (from object)                │
│                 ├─ SUCCESS (200) ─► DEQUEUE ─► remove MUTEX               │
│                 └─ FAILURE ─► exp backoff ×5: 3s→10s→30s→1m→2m            │
│                        each failure → increment attempts in DB (trends)   │
│                        5th failure ─► keep queue (NO loss)               │
│                                    ─► set deliver=false (auto-disable)   │
│                                    ─► log state to DB                    │
│                                    ─► surface OFF flag in dashboard      │
│        ▼                                                                  │
│  (E) END OF PASS                                                          │
│        • update API by customerID → deliver=false for timed-out endpoints │
│        • CACHE READ from Service 1 (refresh accepted-events / flags)      │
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
- Serves reads from an **in-memory cache**. The cache is **refreshed on every
  DB write**; in-flight requests **pause during the refresh**, then resume. A
  request colliding with a refresh sees a **slight latency spike — by design**
  (rationale in `DECISIONS.md`, D-001).

### 4.2 Main Program (Go) — ingest → route → dispatch → deliver
Five stages, run as a continuous `while(true)` loop:

1. **Ingest** — write a durable copy of the event to the DB, then attach an
   **idempotency key** (used as the DB primary key).
2. **Route** — place the event into its customer's queue, keyed by **customer
   ID**.
3. **Worker dispatch** — a Go channel feeds worker routines that iterate the
   array of queues. Each queue is guarded by a **mutex**; a mutexed queue is
   **skipped, never reassigned**, so at most one worker touches a queue at a
   time (preserves per-customer ordering).
4. **Deliver** — read the head item, check its event type against the
   customer's accepted set (from cache), then POST to the endpoint. Success
   dequeues; failure retries with bounded backoff; five failures auto-disables
   the queue without dropping events.
5. **End of pass** — after looping all queues, write any `deliver=false`
   updates to the cache, then **read the cache back** as the source of truth
   for the next pass.

## 5. Data Model

### 5.1 Event object
- Event type — one of the working set (see §5.3).
- **Idempotency key** — attached at ingest, **used as the DB primary key**;
  each event maps **1:1** to its DB row, so we never send the same event twice.
- **`deliver` boolean** — controls whether the item is sent. Toggling it stops
  delivery but **keeps enqueuing** items (non-destructive pause). Flows
  object → DB → cache.
- Endpoint URL — the target the worker POSTs to.

### 5.2 Endpoint model — one-hot event→URL matrix (per customer)
Each customer row uses a **one-hot layout**: per event type, a **flag plus its
own URL**. Example:

| field | value |
|---|---|
| `payment.failed` | `1` |
| `payment.failed_URL` | `https://customer.example/webhooks/payment-failed` |
| `order.created` | `0` |
| `order.created_URL` | `https://customer.example/webhooks/order-created` |

Routing reads the **flag + paired URL** to decide where each event type goes, so
a customer can register a **distinct URL per event type**. Keeping the flag
separate from the URL lets a customer **register a URL without turning delivery
on** — they can pre-plan an endpoint they haven't stood up yet without being
bombarded. (Design stance and alternatives: `DECISIONS.md`, D-013.)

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
| Robust to duplicate delivery | Idempotency key = DB primary key (§5.1) |
| Customers understand what happened | DB event log + attempts + dashboard drill-down (§7) |
| Responsive under load / misbehaving receivers | One-worker-per-queue + skip-mutexed + horizontal scaling |
| UI (register / history / drill-down) | §8 |

## 7. Delivery, Retry & Recovery Behavior

- **Delivery-time filtering.** An event whose type is not in the customer's
  accepted set is **dequeued silently** and the loop moves on. Filtering happens
  at delivery time (via the cache read), enabling **near-real-time** changes to
  a customer's subscription — a change takes effect on the **next cache read**,
  with no multi-minute propagation and no code changes (`DECISIONS.md`, D-009).
- **Success.** Only a **2xx** dequeues the item and releases the queue mutex.
  (Note: "delivered" is inferred from the positive return — see `DECISIONS.md`,
  P-004.)
- **Failure.** **Any non-2xx** — including a **3xx redirect** — is a failed
  delivery: a redirect means the endpoint isn't set up right, so we **do not
  follow it** (it could point anywhere) and instead back off. Bounded
  **exponential backoff, max 5 attempts:**
  `3s → 10s → 30s → 1m → 2m`. Each failure **increments an attempt counter in
  the DB**, enabling trend analysis and full traceability.
- **After 5 failures.** The queue is **kept in place** (no event loss), the
  endpoint is **auto-disabled** (`deliver=false`), the state is **logged to the
  DB**, and the OFF flag is **surfaced in the dashboard** for the customer to
  re-enable.
- **Recovery.** When a disabled queue is re-enabled, we **do not blast the whole
  backlog at once** — events stay staggered so the receiver catches up without
  being overwhelmed.
- **Per-customer backoff (extensibility).** Each customer can choose their own
  backoff curve; **jitter remains service-controlled**.

## 8. UI Scope

A usable web UI, behind login, that lets customers:
- Register / edit endpoints and their accepted event types (takes effect
  near-real-time via the next cache read).
- Toggle `deliver` on/off per endpoint (including re-enabling after an
  auto-disable).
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
| Auto-backoff + self-healing recovery, no drops | **In** — bounded backoff, keep-on-failure, staggered recovery |
| Replay after a chosen point | **Deferred (seam built)** — DB event log + idempotency make it a later DB-wiring add-on |
| Load-test demonstrations | **Out of scope** — external test harness |

Rationale for the conscious cuts is recorded in `DECISIONS.md`.
