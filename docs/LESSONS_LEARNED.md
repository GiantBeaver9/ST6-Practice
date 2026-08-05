# Lessons Learned — Webhook Delivery Service

A running record of what broke, what *looked* broken but wasn't, and what we'd do
differently. Written to be argued with, not to look tidy.

---

## 1. Real defects found (and fixed)

### L-001 — Session cookie: HMAC bytes collided with the field delimiter
- **Symptom.** Under a 30-customer load run, ~4 customers were silently dropped
  (their events showed `filtered`, never delivered). Same customer ids failed
  across repeated runs — deterministic, not random.
- **Root cause.** The session cookie was `base64url(customerID + "." + rawSig)`
  where `rawSig` is the **32 raw bytes** of an HMAC-SHA256. `Customer()` decoded
  and split on the **last `.`**. But a raw HMAC byte can equal `0x2E` (`.`), so
  whenever a customer's signature contained a `.` byte, the split landed inside
  the signature, the recomputed MAC didn't match, and the cookie was rejected.
  P(a random 32-byte sig contains ≥1 `0x2E`) ≈ **11.8%** → ~3.7 of 31 customers;
  we observed 4. Because it depends on the id's hash bytes, it fails the *same*
  ids every time.
- **Effect.** Login set a cookie; the very next request (`POST /endpoints`) was
  bounced to `/login` by the auth middleware. The HTTP calls all returned 303, so
  it looked fine — the endpoint just never persisted.
- **Fix.** Encode the id and signature as **separate base64url fields** joined by
  `.`. base64url's alphabet never contains `.`, so the delimiter is unambiguous.
- **Lesson.** Never use a delimiter byte that can appear inside the binary data
  you're delimiting. Encode each field independently. And: **unit tests that
  check one or two happy inputs can't find an input-dependent bug** — the
  original tests used `"acme"` and `""`, neither of which happened to have a `.`
  in its signature. The regression test now sweeps 500 ids.
- **Detection.** Found only by **load testing at realistic scale** (many distinct
  customer ids through the real login→configure→publish→deliver path). This is
  the single strongest argument for the load harness existing at all.

### L-002 — HTTP delivery followed redirects and accepted non-2xx too loosely
- **Decision made explicit.** Only a **2xx** is a successful delivery. Any
  non-2xx — including a **3xx** — is a failed delivery and triggers backoff.
- **Root cause of the gap.** Go's `http.Client` **follows redirects by default**,
  so a `3xx` from a receiver would be chased to its final code instead of being
  treated as "this endpoint isn't set up right." A redirect target could be any
  host.
- **Fix.** The delivery client sets `CheckRedirect → http.ErrUseLastResponse`
  (don't follow); the engine's default client does the same, so it's safe by
  construction regardless of caller. Tested with a 302 that must not be followed.
- **Lesson.** HTTP client defaults (redirect-following, no timeout) are wrong for
  a webhook *sender*. Make the delivery policy explicit and test it.

### L-003 — Transitive deps missing from `go.sum` blocked parallel builds
- **Symptom.** `pgxpool` pulls `github.com/jackc/puddle/v2` + `golang.org/x/sync`;
  neither landed in `go.sum` until a package actually imported them, so the store
  builders hit `missing go.sum entry` even though their own code was correct.
- **Fix.** Pre-resolve **every** dependency in the foundation phase
  (`go get github.com/jackc/pgx/v5/pgxpool`) before fanning out.
- **Lesson.** Freeze `go.mod`/`go.sum` before parallel agents start, and forbid
  agents from running `go get` / `go mod tidy` / `git checkout` — one agent's
  "helpful" `git checkout -- go.mod` reverted the shared fix mid-run.

### L-004 — `go build ./...` dropped stray binaries into the repo
- **Symptom.** `loadgen/loadgen` and `mock-receiver/mock-receiver` got committed —
  `go build ./...` in a module whose `main` package is at the root writes a binary
  named after the directory.
- **Fix.** Removed them; `.gitignore`s the two paths.
- **Lesson.** Build to a temp dir (`-o $TMP/bin`) or `.gitignore` module binaries.

---

## 2. Failure hypotheses that did **not** hold up

Documented on purpose — chasing the wrong cause is most of debugging, and the
red herrings here were reasonable.

### N-001 — "Round-robin scheduler is starving a queue" — **did not hold**
- **Why we suspected it.** Exactly one customer's events went missing under load,
  in the *noisy-neighbor* path — precisely where a fairness/liveness bug would
  show. A tempting story: a queue appended during scheduling never gets a cursor
  visit.
- **What disproved it.** Per-customer status in the event-handler showed the
  missing events as **`filtered`, not `pending`** — the engine *did* process
  them; it dropped them at the config-filter step. And at N=5 every customer
  delivered 100%; the failure only appeared with more ids. A starvation bug would
  leave events `pending` and wouldn't care about *which* ids.
- **Lesson.** Let the state tell you: `filtered` vs `pending` vs `suspended`
  localized the fault to config/auth, not concurrency. The **deterministic
  per-id** signal ("same ids every run") is the fingerprint of input-dependent
  logic, not a race.

### N-002 — "The config-propagation gap is a service bug / lost events" — **did not hold**
- **Why it looked bad.** An early run showed `normal delivered 125 != 150`, which
  reads as "we lost 25 events."
- **What it actually was.** Two overlapping causes. (a) Late filtering (D-009) is
  *designed* to drop an event whose customer isn't yet in the event-handler's
  snapshot — a demo-timing artifact fixed by confirming config propagation before
  publishing, not a service fault. (b) Underneath it, L-001 was masking as the
  same symptom. Fixing the harness timing revealed the residual, which was the
  real auth bug.
- **Lesson.** When two causes produce one symptom, isolate the variables:
  checking **registration alone, with no load**, is what exposed that 4 customers
  had *empty* endpoint lists — separating "did it register?" from "did it
  deliver?".

### N-003 — "One worker per customer" — **wrong mental model**
- The design is a **fixed worker pool** (`EH_WORKERS`, default 5) round-robining
  across all customer queues, one worker per queue *at a time* — not a goroutine
  per customer. With 30 customers and 5 workers the round-robin is what delivers
  fairness; naming it "a worker per customer" hides the mechanism that matters.

---

## 3. Process lessons

- **A frozen contract enables real parallelism.** `docs/CONTRACT.md` (and
  `docs/TESTING.md`) let ~10 agents build disjoint files against stable
  interfaces; the orchestrator green-gated each before integration. Interface
  drift, the usual failure of parallel builds, never happened.
- **Load testing earns its keep.** Every unit was green, `go vet` clean, and the
  end-to-end smoke test passed — yet a 12%-of-users auth bug sat undetected until
  a realistic multi-customer load exercised many distinct ids. Unit + smoke tests
  prove the paths you thought of; load tests find the ones you didn't.
- **Orchestrator verifies, never trusts.** Every subagent's "tests pass" was
  re-run by the orchestrator. Cheap, and it's how the `go.sum` gap surfaced.
- **Corrections are normal.** The DB topology started as "one instance, two
  databases" and was corrected to "each area owns its own Postgres." Encoding the
  seam (each service takes its own `DATABASE_URL`) meant the *code* didn't change
  — only compose + docs did.
