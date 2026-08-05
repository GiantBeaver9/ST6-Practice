# TESTING & LOAD — contract for the mock receiver, seeder, and load generator

Phase-2 tooling to seed data and exercise the delivery service under load,
including the noisy-neighbor / fat-neighbor scenarios from the PRD stretch goals.
This is the frozen contract these three tools share.

Modules/paths:
```
mock-receiver/            module github.com/giantbeaver9/st6-practice/mock-receiver   (deployable service)
loadgen/                  module github.com/giantbeaver9/st6-practice/loadgen         (CLI / one-off job)
customer-service/cmd/seed (in the customer-service module; reuses internal/store)
```

## 1. mock-receiver — target endpoints + observability

A single deployable HTTP service (listens on `$PORT`, else `MOCK_ADDR`, default
`:9099`) that customer endpoints point at. Behavior is chosen by path so one
instance covers every case:

| path      | response                                             |
|-----------|------------------------------------------------------|
| `/ok`     | `200`                                                |
| `/bad`    | `400`                                                |
| `/err`    | `500`                                                |
| `/slow`   | `200` after a delay (`?ms=` or `SLOW_MS`, default 2000) — ties up one delivery worker for its backoff-free duration |
| `/flaky`  | `500` with probability `?rate=` (default 0.3), else `200` — for self-healing tests |

Every request is recorded. The **customer id is taken from the `c` query param**
(the seeder encodes it into each endpoint URL, e.g. `/ok?c=cust-004`); absent →
`"unknown"`. Also captured: path, `X-Event-Id`, `X-Event-Type`, receipt time.

- `GET /stats` → JSON:
  ```json
  {
    "total": {"received": 1234, "by_status": {"200": 1200, "500": 34}},
    "customers": {
      "cust-004": {"received": 40, "by_status": {"200": 40},
                   "first_unix_ms": 1723300000000, "last_unix_ms": 1723300005000}
    }
  }
  ```
- `POST /reset` → clears all stats, `200`.
- `GET /healthz` → `200`.

Concurrency-safe (delivery hits it from many workers at once).

## 2. seed — customers + endpoints (and DB creation)

`customer-service/cmd/seed`, reusing `internal/store`. Flags:

- `-database-url` (webhook_customers DSN; falls back to `DATABASE_URL`)
- `-admin-url` + `-create-databases` — connect to an admin DSN and
  `CREATE DATABASE webhook_customers` / `webhook_events` if missing (Railway
  one-instance case). No-op-safe if they already exist.
- `-store` (`postgres`|`memory`, default postgres for seeding a real DB)
- `-receiver-base` (e.g. `https://mock.up.railway.app` or `http://localhost:9099`)
- `-customers N` — number of **normal** customers (`cust-000`…`cust-(N-1)`)
- `-event-type` (default `order.created`)
- `-password` (default `pw`)
- `-noisy-id` (default `noisy`) + `-noisy-behavior` (`ok`|`slow`|`err`|`flaky`, default `ok`)
- `-normal-behavior` (default `ok`) + `-slow-ms` (default 2000)

Behavior→path map: `ok`→`/ok`, `err`→`/err`, `slow`→`/slow?ms=<slow-ms>`,
`flaky`→`/flaky`, `bad`→`/bad`. The seeder appends `c=<customerID>` to every URL
(`&` if the path already has a query). Each customer is subscribed to
`-event-type` with `deliver=on`. Idempotent (upserts). Prints a summary.

## 3. loadgen — publish load + fairness verdict

`loadgen` module CLI. Publishes to `<event-handler>/publish` bodies
`{"customer_id","event_type","payload":{"seq":n,"sent_unix_ms":..}}`. Flags:

- `-event-handler-url` (e.g. `https://eh.up.railway.app` or `http://localhost:8090`)
- `-mock-url` (mock-receiver base, for `/stats`)
- `-mode` (`uniform`|`noisy`|`slow-neighbor`)
- `-customers N` (must match what was seeded), `-noisy-id` (default `noisy`)
- `-event-type` (default `order.created`)
- `-normal-count` (events per normal customer, default 50)
- `-noisy-count` (events for the noisy customer, default 5000)
- `-concurrency` (default 32), `-timeout` (drain wait, default 60s)

Flow: `POST /reset` on the mock → publish per mode → poll `/stats` until totals
stabilize or `-timeout`. Modes:

- **uniform** — every customer (incl. noisy) publishes `-normal-count`. Baseline.
- **noisy** — the noisy customer floods `-noisy-count`; each normal publishes
  `-normal-count`. Volume fairness.
- **slow-neighbor** — same publish shape as noisy but assumes the noisy customer
  was seeded with `-noisy-behavior slow`; shows a slow endpoint ties up only its
  own worker.

**Fairness verdict (the point of the tool).** From `/stats`, compute for the
**normal** group vs the **noisy** customer: total delivered, and wall-clock from
first to last receipt (drain time). Report a table and a verdict:

- Volume fairness holds when the normal group reaches ~100% delivered in a small
  fraction of the noisy customer's drain time — normal customers are **not stuck
  behind** the flood (round-robin gives each queue one item per pass).
- Print `FAIRNESS: PASS` when normal-group drain time ≤ (a configurable fraction,
  default 0.5) of the noisy drain time AND normal delivered == normal published;
  else `FAIRNESS: OBSERVE` with the numbers. Never crash on partial data.

## 4. Railway topology (see docs/DEPLOY.md)

Default: **one Postgres instance, two databases** (`webhook_customers`,
`webhook_events`). Each service dials its own database with its own pool, so pool
isolation holds (one busy service's pool draining never touches the other's
slots). Alternative: two Postgres services, each service pointed at its own —
supported by simply setting each `DATABASE_URL`; skip `-create-databases`.
All services listen on `$PORT`. Services reach each other over Railway private
networking (`*.railway.internal`); loadgen and the browser hit public domains.
