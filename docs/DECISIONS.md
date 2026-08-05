# Decisions & Tradeoffs — Webhook Delivery Service (ST6 Project 1)

This log records the load-bearing architectural decisions, the alternatives
considered, what each choice gives up, and the known gaps we consciously accept.
Context and requirements live in `PRD.md`.

A note on method: information about the operating environment was intentionally
withheld in the brief. The guiding principle throughout is to **anticipate the
unknowns and encode the tradeoff at the seam** rather than hard-assume a single
answer — so several decisions below deliberately leave a choice open to the
company while shipping a sensible default.

---

## Decision Records

### D-001 — Service 1 is a standalone data service with a read-through cache
- **Decision.** A standalone data service owns the SQL database (system of
  record) and serves reads from an in-memory cache. Its connection pool is
  **reused, never closed**, so the API's SQL connection is never the point of
  failure. The cache is **refreshed on every DB write**; requests **pause during
  the refresh**, then resume.
- **Tradeoff.** A request colliding with a refresh sees a **slight latency
  spike** — accepted by design.
- **Why.** Cache reads avoid an extra **I/O + round-trip to SQL** on every
  lookup. Amortized over a full day of traffic, the repeated SQL round-trips
  would cost **more** total latency than the occasional pause-on-write. We trade
  rare small spikes for a faster steady state on reads.

### D-002 — Persist a durable copy of every event, then attach an idempotency key
- **Decision.** On ingest, write the event to the DB **first** (durable copy),
  then attach an **idempotency key** for use when shipping to customers.
- **Why.** Durability before delivery is what makes "no lost events" possible;
  the key is the basis for duplicate-safety (D-007).

### D-003 — Fan out by customer into an array of queues
- **Decision.** Route each event on **customer ID** into that customer's own
  queue. The **outer array is the fairness iterator** (round-robin across
  customers). A new customer **appends** a queue; an **empty queue is kept**, not
  removed.
- **Tradeoff.** Idle empty queues occupy a little memory.
- **Why.** Repeatedly tearing down and re-instantiating queues would cost more
  than keeping idle empties resident. Temporary emptiness is not a delete signal.

### D-004 — Delivery loop: mutex per queue, skip (don't steal) mutexed queues
- **Decision.** A Go channel feeds worker routines over the array. Each queue is
  guarded by a **mutex**. A mutexed queue is **skipped**, never reassigned to
  another worker.
- **Why.** At most one worker per queue at a time guarantees **in-order delivery
  per customer** and is the foundation of the fairness property (D-012).

### D-005 — Retry: bounded exponential backoff, then auto-disable (no drop)
- **Decision.** On failure, retry with **exponential backoff, max 5 attempts**:
  `3s → 10s → 30s → 1m → 2m`. Each failure **increments an attempt counter in the
  DB**. After the fifth failure, **keep the queue** (no loss), set
  `deliver=false` (auto-disable), log the state to the DB, and surface the OFF
  flag in the dashboard. On re-enable, the backlog is **staggered**, not blasted.
- **Extensibility.** Each customer can choose their own backoff curve; **jitter
  stays service-controlled**.
- **Why.** Bounded retries recover from transient failures without hammering a
  down receiver; keeping the queue preserves the no-loss guarantee; DB attempt
  counts give traceability and trend analysis (e.g. "at x:30 it usually takes
  3–5 requests").

### D-006 — `deliver` boolean: pause without loss
- **Decision.** The event/endpoint object carries a **`deliver` boolean**.
  Updating it flows object → DB → cache. Effect: **stop delivering, keep
  enqueuing.**
- **Why.** A non-destructive pause lets a customer (or the auto-disable path)
  halt delivery while the service retains everything for later.

### D-007 — Idempotency: our key is the DB primary key; receiver dedup is theirs
- **Decision.** Our **idempotency key is the DB primary key**, with each event
  mapped **1:1** to its row. This prevents *us* from sending the same event twice
  (no collisions, no accidental resends). **Receiver-side duplicate suppression**
  (acting on the key to avoid double-processing) is the **consumer's**
  responsibility.
- **Why.** We can guarantee our own side cleanly; we cannot guarantee the
  receiver's processing semantics, so we provide the key and let them enforce
  dedup.

### D-008 — Array-of-queues over a pure queue (traceability > latency)
- **Decision.** Use per-customer queues with per-queue processing rather than a
  single pure queue that batch-pulls 5–10 items and fans them out via channels.
- **Tradeoff.** Potentially **higher latency** than batch-pulling from one queue.
- **Why.** Far better **per-request traceability** — we can trace individual
  requests and attempts. Traceability is the more important property here.

### D-009 — Filter at delivery time (late), not at ingest (early)
- **Decision.** Filter events against the customer's accepted set **at delivery
  time**, using the freshest cache read — not early at ingest. Non-accepted
  events are **dequeued silently**.
- **Tradeoff.** Some objects are carried further than strictly necessary and then
  dropped late. Early filtering is possible and has its own tradeoffs.
- **Why.** Late filtering enables **near-real-time** subscription changes: a
  change takes effect on the **next cache read** instead of requiring
  multi-minute propagation or code changes.

### D-010 — UI: accept generated UI; reward is architecture, not aesthetics
- **Decision.** The UI must be usable and functional (register endpoints, browse
  history, drill into failures, toggle delivery), but visual polish is not a
  priority. Generated UI output is acceptable.
- **Why.** The value of this project is in the architecture and the explicit
  tradeoff reasoning, not in visual design.

### D-011 — Ordering via arrival-order enqueue (no timing-reorder layer)
- **Decision.** Items are **enqueued in arrival order** and delivered FIFO per
  queue; the single-worker-per-queue invariant preserves order. We **do not** add
  timing-based reordering queues.
- **Tradeoff.** A slow receiver can perturb strict ordering in edge cases.
- **Why.** A reordering layer is a large latency/complexity cost for marginal
  correctness. **"99.9% right and fast" beats "100% right and much slower."**

### D-012 — Noisy-neighbor fairness via one-worker-per-queue
- **Decision.** Because a queue is mutexed and workers bind to **one queue at a
  time**, **no customer is ever guaranteed more than one worker**.
- **Why.** A single flooded queue can occupy at most one worker, so it **cannot
  monopolize compute** — the other customers keep flowing. (The cost side of this
  same invariant is P-001.)

### D-013 — Endpoint model: one-hot event→URL mapping per customer
- **Decision.** Each customer row is a **one-hot** matrix: per event type, a
  **flag plus its own URL**. Routing reads the flag + paired URL.
- **Tradeoff.** One-hot is generally considered bad practice; this is a
  deliberate exception because the domain *is* a subscription matrix (which
  events → which URL).
- **Why.** Separating the flag from the URL lets a customer **register a URL
  without turning delivery on** — they can pre-plan an endpoint they haven't
  stood up yet without being bombarded. If presence-of-URL alone meant "deliver,"
  we could flood a reserved-but-not-ready endpoint.
- **Left open to the company** (encode the seam, don't hard-assume): (1) a
  **default URL** that receives everything, or (2) **each event type managed
  fully independently** (the current one-hot leaning).

### D-014 — Considered: batch/array delivery (currently out of scope)
- **Decision.** Considered but not adopted now: queue ~5 items and **send an
  array of events** for the receiver to process — **always sending arrays**, even
  when the array holds a single item.
- **Why it's attractive.** A strong lever against **backpressure buildup**. The
  strict one-by-one fairness rule introduces constraints that array delivery
  would relieve.
- **Status.** Out of scope for this build; recorded as the natural next
  evolution if backpressure becomes real. Single-item send is a conscious
  simplification.

---

## Known Pitfalls & Gaps (consciously accepted)

These are documented on purpose. None is engineered around, because none is a
large enough issue to justify the complexity right now.

### P-001 — Worker starvation when many endpoints are down
- **Shape.** A worker is **fully stuck on its one customer** through the entire
  backoff window (it holds the mutex and does not move on). With, say, 5 workers
  and 4 endpoints down, only ~1 worker is effectively delivering for up to 2
  minutes.
- **Scope correction.** A **single slow endpoint does not hurt the system** — it
  ties up only its own worker, and event API calls are generally fast, so the
  rest still feel near-instantaneous. This is only a concern in the pathological
  *all-workers-stuck* case.
- **Documented tradeoff (accepted).** If **all workers stall simultaneously**,
  the overwhelmingly likely root cause is a **larger cloud/infrastructure
  outage**, not a flaw in this design. In that world, **~4 minutes of workers
  spinning on backoff is far less worrisome than, say, AWS us-east-1 going
  down** — when the underlying platform is down, webhook delivery latency is not
  the headline problem. We therefore consciously accept this failure mode rather
  than adding complexity to defend against it, and rely on **horizontal scaling**
  for the non-pathological load cases. This is a deliberate, documented tradeoff,
  not an oversight.

### P-002 — Memory growth from backlog while an endpoint is paused/down
- **Shape.** While requests stack up in a queue, **RAM and local storage** rise
  (CPU stays steady). Worst case: a customer down for **multiple days** produces
  a very large backlog.
- **Position.** Not pre-optimizing — it's an unlikely scenario, events are small
  (bytes to a few KB), and the backlog would have to reach **hundreds of
  thousands to millions** of objects to matter.
- **Extensible mitigation (documented, not built).** Add a **`delivered` flag**
  in the DB; if a queue exceeds a size threshold **and** its deliver flag is off,
  **remove the in-memory queue** (events stay safe in the DB); add a
  **backlog-drain function** that redelivers those DB objects separately with
  **jitter + backoffs**; once cleared, **re-enable** the queue. Idempotency is
  preserved throughout, so repeated sends won't duplicate on the receiver side.

### P-003 — DB contention as workers scale horizontally
- **Shape.** Horizontal scaling means **20+ workers** could all hit the DB from
  the main program concurrently.
- **Possible future fix.** Put an **API call / dedicated worker in front of the
  DB** to broker access.
- **Position.** Not important now — we're unlikely to exceed ~20 workers. A
  future decision contingent on observed speed; unlikely to bite, but
  acknowledged as theoretically possible.

### P-004 — "Delivered" is inferred from a positive HTTP return
- **Shape.** We treat an HTTP **`200` as "delivered."** A 200 does not strictly
  prove the receiver durably processed the event, so there is a gap between
  "we got a 200" and "the receiver truly handled it."
- **Mitigation path.** The later redelivery system is simply **checkboxes to
  re-enqueue** those items from the DB; idempotency makes re-sends safe.
- **Position.** A gap worth knowing, not a large issue, not engineered around.

---

## Extensibility Seams

- **Array-of-queues** — backbone for fairness and per-endpoint isolation.
- **DB-backed event log** (idempotency key = primary key) — enables a future
  **replay / enqueue-from-DB** service.
- **`deliver` / `delivered` booleans** — control seam for pause/resume and
  backlog offload.
- **Horizontal worker scaling** — scaling seam for the starvation pitfall
  (P-001).
- **Backlog-drain function** (jittered redelivery from DB) — seam for the memory
  pitfall (P-002).
- **DB access broker** (API/worker in front of the DB) — future seam for scaling
  contention (P-003).
- **Batch/array delivery** (D-014) — seam for relieving backpressure if
  one-by-one sending becomes a constraint.

---

## Stretch-Goal Disposition (conscious decisions)

The brief states stretch goals are optional, that a clean solid core beats a
broken reach, and that **attempting-and-consciously-cutting (with reasons) is a
perfectly good outcome** while quietly breaking the basics is not.

- **Ordering (per-queue, arrival order)** — **In.** D-011.
- **No slow endpoint delays others** — **In / satisfied** by one-worker-per-queue
  (P-001 scope correction).
- **Noisy-neighbor fairness** — **In.** D-012.
- **Auto-backoff + self-heal recovery, no drops** — **In.** D-005.
- **Replay after a chosen point** — **Consciously deferred.** The seam is built:
  the DB is the event log and idempotency makes replay duplicate-safe, so it's
  achievable later with a bit of DB wiring + enqueuing from the DB. Not
  implemented now.
- **Load-test demonstrations** — **Out of scope.** Done by an external "test
  bomb" bursting events across ~30 customers; the architecture is designed to
  exhibit the properties when such a test is run.
