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

### D-001 — Service 1 is a standalone data service with a config read-through cache
- **Decision.** A standalone data service owns the SQL database (system of
  record) and serves **endpoint configuration** (accepted event types, area
  URLs, per-area `deliver` flags) from an in-memory cache. Its connection pool is
  **reused, never closed**, so the API's SQL connection is never the point of
  failure. The cache holds **slow-changing config only** and is refreshed on a
  **config change**, not on the high-frequency event/attempt writes. On a change,
  the update is **pushed** to the delivery loop: a queue that is **empty skips the
  reread**; a queue **with work rereads** so the change takes effect on its next
  pass.
- **Tradeoff.** A queue with in-flight work that collides with a config push sees
  a **slight latency spike** — accepted by design, and scoped to active queues
  only.
- **Why.** Scoping the cache to config means the constant stream of event and
  attempt writes never invalidates it, so there is **no stop-the-world refresh
  under delivery load**. Cache reads still avoid a SQL round-trip on every routing
  decision; the only refresh cost is paid on the rare config edit, and only by
  queues actually doing work.

### D-002 — Persist a durable copy of every event, then assign its keys
- **Decision.** On ingest, write the event to the DB **first** (durable copy),
  then attach the **client idempotency key** and assign the **server per-stream
  sequence** (D-007) for use when shipping to customers.
- **Why.** Durability before delivery is what makes "no lost events" possible;
  the keys are the basis for duplicate-safety and ordering (D-007).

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

### D-005 — Retry: two-phase — in-memory skip-count (hot), then cold `next_try_at` (no drop)
- **Decision.** Failure handling runs in two phases:
  - **Hot phase (in-memory, no per-attempt DB write).** Each **area** of the queue
    head carries a small integer **skip counter** (so a dead `prod` never backs off
    a healthy `dev`). A worker only attempts an area when its counter is `0`;
    otherwise it **decrements and moves on immediately** — the worker never sleeps
    and never holds a queue through a backoff window. On
    failure, the counter is re-armed to an escalating value
    (`10 → 50 → 100 → 1000`). The wall-clock delay is however long those skips
    take to burn down at the loop's current speed, which yields **backoff and
    jitter for free** — roughly 1–5s early, 10–40s later, widening as failures
    mount — with no timer subsystem.
  - **Cold phase (DB-backed, rare).** After ~10 hot failures the item is already
    hours of accumulated backoff deep, and continuing to hot-spin only grows the
    backlog. At that point we write a single **`next_try_at`** (e.g. +2h), take
    the area out of the hot loop, raise the area's **`failure`** flag (a system
    auto-disable, distinct from a customer `deliver=false` pause — D-006), and
    surface it in the dashboard. When `next_try_at` fires we send **one probe** (a
    re-attempt of the pending head): success **clears the `failure` flag**, resets
    the whole ladder, and the area returns to live; failure re-arms another 2h
    interval. Recovery is therefore **automatic** (no human step required), only
    ever touches `failure`-disabled areas, and never overrides a customer pause.
- **Response-code policy.** `4xx` is **retried** — a not-yet-stood-up or
  misconfigured receiver is common and resolves on its own (e.g. a `404` before
  the endpoint is deployed, or a payload the receiver isn't accepting yet). `5xx`
  is treated as **non-transient by policy**: we stop retrying and **dead-letter**
  the item (kept durably in the DB, surfaced for replay) rather than re-sending an
  identical payload into a receiver that is erroring on it. Nothing is dropped —
  the no-loss guarantee holds through the dead-letter path.
- **Extensibility.** The skip ladder and cold interval are per-area tunable; the
  escalation shape stays service-controlled.
- **Why.** Skip-counting keeps the hot path entirely in memory (no per-attempt DB
  write, no timer heap), makes backoff self-jittering, and — crucially — frees the
  worker instantly instead of parking it through a backoff window. The cold phase
  caps unbounded backlog growth while preserving automatic self-heal, and the DB
  carries a `next_try_at` only for the rare chronically-failing case rather than a
  timestamp per attempt.

### D-006 — Two off-switches: `deliver` (customer pause) and `failure` (system auto-off)
- **Decision.** Delivery is gated by **two independent booleans**, both flowing
  object → DB → cache, both with the same effect — **stop delivering, keep
  enqueuing** (non-destructive, no loss):
  - **`deliver`** — the **customer's** pause/resume switch. Off until the customer
    turns it back on; the self-heal path never touches it.
  - **`failure`** — a **system** auto-off, raised after the failure threshold
    (8 timeouts / ~10 mixed — D-015/D-016). The self-heal probe (D-005) is the
    only thing that clears it, on a successful recovery.
- **Why.** Splitting the two prevents self-heal from silently re-enabling an
  endpoint a customer deliberately paused, and gives the dashboard **double
  traceability** — "off because *you* paused it" vs "off because it's *failing*" —
  on top of the per-attempt failure traces we already keep.

### D-007 — Idempotency and ordering use two distinct keys
- **Decision.** Two separate fields, because they solve two different problems:
  - **Client idempotency key** — supplied (or derived) at **ingest** and used to
    **dedup the publish side**: a publisher that retries `POST /events` (timeout,
    network blip) does not create two logical events. This is the key we hand to
    receivers, so **receiver-side duplicate suppression** stays the consumer's
    responsibility.
  - **Server per-stream sequence** — a monotonic number assigned per ordered
    stream, used for **ordering (D-011)** and as the **replay cursor**. It is what
    lets per-endpoint order survive a process restart (reconstructed from the DB
    in sequence order) and lets replay resume from a chosen point.
- **Why.** A client-supplied dedup key cannot double as a monotonic ordering
  sequence, and a server sequence cannot dedup a client's retries. Separating them
  keeps both guarantees clean; collapsing them into one field would break one or
  the other. We guarantee our own send/ordering cleanly; we cannot guarantee the
  receiver's processing semantics, so we provide the idempotency key and let them
  enforce dedup.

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
  change takes effect on the **next pass** (via the pushed config reread, D-001)
  instead of requiring multi-minute propagation or code changes.

### D-010 — UI: accept generated UI; reward is architecture, not aesthetics
- **Decision.** The UI must be usable and functional (register endpoints, browse
  history, drill into failures, toggle delivery), but visual polish is not a
  priority. Generated UI output is acceptable.
- **Why.** The value of this project is in the architecture and the explicit
  tradeoff reasoning, not in visual design.

### D-011 — Ordering via arrival-order enqueue (no timing-reorder layer)
- **Decision.** Items are **enqueued in arrival order** and delivered FIFO per
  queue; the single-worker-per-queue invariant preserves order. We **do not** add
  timing-based reordering queues. Arrival order is anchored by the **server
  per-stream sequence (D-007)**, so FIFO is reconstructable from the DB after a
  restart rather than living only in memory.
- **Tradeoff.** A slow receiver can perturb strict ordering in edge cases.
- **Why.** A reordering layer is a large latency/complexity cost for marginal
  correctness. **"99.9% right and fast" beats "100% right and much slower."**

### D-012 — Noisy-neighbor fairness via one-worker-per-queue
- **Decision.** Because a queue is mutexed and workers bind to **one queue at a
  time**, **no customer is ever guaranteed more than one worker**. The mutex is
  held only for the duration of an actual delivery pass (the per-area fan-out
  calls), **not** through backoff — backoff is skip-counting (D-005), so a
  backed-off queue holds nothing.
- **Why.** A single flooded queue can occupy at most one worker, so it **cannot
  monopolize compute** — the other customers keep flowing. Because backoff no
  longer parks a worker, a *failing* queue does not subtract from the pool either.
  (The residual cost of the skip model is P-001.)

### D-013 — Endpoint model: one-hot event→URL matrix, with per-event **areas**
- **Decision.** Each customer row is a **one-hot** matrix: per event type, a
  **flag plus its own URL**. Each event type additionally fans out across a small
  fixed set of **areas** (default three: `test`, `dev`, `prod`), so one event type
  can target multiple URLs. **Each area carries its own URL, its own `deliver`
  flag, and its own failure/skip state**, independent of its siblings.
- **Delivery.** When a worker delivers an event, it makes **one call per enabled
  area** for that event type; the per-area calls are independent, so a **dead or
  disabled area backs off (or auto-disables) on its own without blocking a healthy
  sibling area**. This is how "deliver to all matching endpoints" is satisfied
  while keeping per-endpoint isolation.
- **Tradeoff.** One-hot is generally considered bad practice; this is a deliberate
  exception because the domain *is* a subscription matrix (which events → which
  URLs). Areas are a **fixed small set** on the assumption that fan-out per event
  type does not grow large; a customer needing arbitrarily many sinks is out of
  scope for this build.
- **Why.** Separating the flag from the URL lets a customer **register a URL
  without turning delivery on** — pre-planning an endpoint they haven't stood up
  yet without being bombarded. Per-area flags + failure state give each sink its
  own on/off and its own backoff, so one sink's outage never starves another.
- **Left open to the company** (encode the seam, don't hard-assume): (1) a
  **default URL** that receives everything, (2) each event type managed fully
  independently (current leaning), or (3) promoting **areas** from a fixed set to
  an arbitrary list of named sinks if fan-out demand grows.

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

### D-015 — HTTP timeout ladder, and 8 timeouts removes the in-memory queue
- **Decision.** Each delivery POST has a **per-attempt timeout**: **5s on the
  first attempt, 10s on the second, then leveled at 10s** for all later attempts.
  A timeout counts as a **delivery failure** and feeds the same skip ladder
  (D-005). A running count of **8 timeouts** for an area trips the **removal
  path**: that **area is removed from active delivery** (its in-memory backlog
  released), its **events remain durable in the DB**, and redelivery continues
  from the DB via the cold `next_try_at` path (by per-area sequence) — so nothing
  is lost. The customer's queue keeps serving its healthy areas.
- **Why (timeout values).** These are POSTs; the acknowledgement should be quick,
  and in the common case it lands in **milliseconds**. The 5s→10s headroom exists
  only for the occasional slow receiver — anything beyond that just **holds up the
  worker**, since the queue mutex (D-004/D-012) is held for the duration of the
  in-flight call. The timeout is therefore the concrete **ceiling on how long a
  single slow receiver can occupy its own queue** (≤10s per attempt).
- **Why (8-timeout removal).** A sustained timeout is the strongest "nothing is
  listening" signal — worse than a fast `4xx`, which at least proves something
  answered. After 8 of them, continuing to hot-spin an apparently-dead endpoint
  only grows the backlog, so we pull that **area** out of active delivery (the seam
  in P-002) and let the durable DB copy drive cold, jittered redelivery until it
  recovers.

### D-016 — Two failure counters (timeout cap of 8 vs mixed-failure cold at ~10)
- **Decision.** Removal/cold transition is driven by **two independent counters**,
  deliberately **not unified**: a **timeout counter** trips at **8**, while the
  **general (mixed soft-failure) counter** rides to **~10** before going cold
  (D-005, D-015).
- **Tradeoff.** Two thresholds is slightly more per-area state and bookkeeping
  than a single counter. Accepted for the asymmetry it buys.
- **Why.** A **timeout means nothing answered at all**; a **`4xx` means something
  answered** and may self-correct (a deploy, a config change, an endpoint coming
  online). Collapsing them to one number would either pull live-but-erroring
  endpoints too aggressively or let truly-dead ones hot-spin too long. Distinct
  thresholds encode "dead answers sooner than erroring."
- **Left open to the company.** Could later unify into a single **weighted**
  counter (e.g. a timeout counts as ~1.25 failures) if the two-counter bookkeeping
  proves not worth the fidelity.

### D-017 — Security: tenant isolation is designed in; SSRF/HMAC are a deferred fast pass
- **Tenant isolation (designed in, not deferred).** Every event and every row is
  keyed by a **root customer ID** — the same spine that already drives routing and
  fairness (D-003). The API/UI **scope every read to the authenticated customer's
  ID**, so one customer can never see another's endpoints, events, or delivery
  history. This was always the intent; it needed a coherent statement, not more
  design.
- **SSRF (deferred, seam noted).** We POST to customer-controlled URLs, so an
  **egress guard** (block loopback / link-local / internal ranges, optional
  allowlist) belongs at the **delivery boundary** — one validation layer at the
  POST seam, addable without touching the pipeline.
- **Payload signing / HMAC (deferred, seam noted).** A **per-payload signature
  header**, computed at the same delivery seam, lets receivers verify the webhook
  is genuinely ours (and trust the idempotency key they dedup on).
- **Why defer.** These are real but were **not high on the brief's priority
  list**, and the bigger question they touch — harden **in-process**, or
  **partition the service into per-customer apps** (which hands us isolation,
  blast-radius containment, and much of the SSRF/tenancy boundary almost for
  free) — deserves **trial by fire first**. Over-engineering an in-process
  security layer that could slow the whole system, when a per-customer partition
  may make most of it moot, is the wrong order. We encode the seams
  (delivery-boundary validation, customer-ID segregation) and revisit once real
  load tells us which way to partition.

---

## Known Pitfalls & Gaps (consciously accepted)

These are documented on purpose. None is engineered around, because none is a
large enough issue to justify the complexity right now.

### P-001 — Ring-scan cost and load-coupled skip intervals
- **Shape.** Because backoff is skip-counting (D-005), workers must still **visit**
  a backed-off queue to decrement its counter, so per-pass work scales with the
  number of resident queues (D-003 keeps empties). And because a "skip" is
  denominated in **loop iterations**, the real-time backoff interval **varies with
  overall load** — faster when the system is idle, slower when busy.
- **Scope correction.** Workers are **never blocked**: a peek-and-decrement is
  microseconds, so a failing endpoint no longer subtracts a worker from the pool
  the way a sleep-hold would. The old "all-workers-stuck through the backoff
  window" failure mode is **designed out**, not accepted.
- **Documented tradeoff (accepted).** The load-coupling is a feature at the margin
  (a busier system backs off harder) and bounded at the tail by the **cold
  `next_try_at` phase**, which pulls chronically-failing endpoints out of the hot
  ring entirely. The residual ring-scan cost is covered by **horizontal scaling**
  until a ready-queue index (only visit due, non-empty queues) becomes worth
  building. This is a deliberate, documented tradeoff, not an oversight.

### P-002 — Memory growth from backlog while an endpoint is paused/down
- **Shape.** While requests stack up in a queue, **RAM and local storage** rise
  (CPU stays steady). Worst case: a customer down for **multiple days** produces
  a very large backlog.
- **Position.** Not pre-optimizing — it's an unlikely scenario, events are small
  (bytes to a few KB), and the backlog would have to reach **hundreds of
  thousands to millions** of objects to matter.
- **Removal path (partially wired via D-015).** The **8-timeout cap (D-015)**
  already triggers in-memory queue removal for apparently-dead endpoints; the
  general **size-threshold** version remains a seam: add a **`delivered` flag** in
  the DB; if a queue exceeds a size threshold **and** it is off (customer
  `deliver` off or system `failure` set), **remove the in-memory queue** (events
  stay safe in the DB); add a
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
- **Shape.** We treat any HTTP **`2xx` as "delivered."** A 2xx does not strictly
  prove the receiver durably processed the event, so there is a gap between
  "we got a 2xx" and "the receiver truly handled it."
- **Mitigation path.** The later redelivery system is simply **checkboxes to
  re-enqueue** those items from the DB; idempotency makes re-sends safe.
- **Position.** A gap worth knowing, not a large issue, not engineered around.

---

## Extensibility Seams

- **Array-of-queues** — backbone for fairness and per-endpoint isolation.
- **DB-backed event log** (client idempotency key + server per-stream sequence)
  — the sequence is the replay cursor; enables a future **replay /
  enqueue-from-DB** service.
- **`deliver` / `failure` / `delivered` booleans** — control seam for customer
  pause, system auto-off, and backlog offload.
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
- **Auto-backoff + self-heal recovery, no drops** — **In.** D-005 (skip-count hot
  phase + cold `next_try_at` probe that auto-resets on recovery), gated by the
  system `failure` flag vs the customer `deliver` pause (D-006).
- **Replay after a chosen point** — **Consciously deferred (path named).** The
  seam is built: the DB is the event log, the **per-stream sequence (D-007)** is
  the replay cursor, and the client idempotency key makes replay duplicate-safe.
  - **The path.** A manual redelivery service (ours or client-triggered) reads
    events **from sequence A through X** off the DB and re-injects them **through
    the single consumer** — preserving chronological order and the no-reorder
    invariant (drain-then-resume, or fresh-sequence re-enqueue at the tail; the
    two-stream race never arises because there is never a second consumer).
  - **Playback for viewing is already available.** The event log and its delivery
    history are browsable now (§8); only the *redelivery* is deferred.
  - **Why not yet.** (1) On-demand replay for **all** customers risks
    **overwhelming the DB connection pool** (P-003); and (2) we don't yet know
    **how customers will actually use replay** — from-a-point, full re-sync,
    selective — so committing a concrete mechanism now is **premature**. Better to
    see real usage before fixing a shape.
- **Load-test demonstrations** — **Out of scope.** Done by an external "test
  bomb" bursting events across ~30 customers; the architecture is designed to
  exhibit the properties when such a test is run.
