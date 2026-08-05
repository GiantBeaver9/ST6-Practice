# DEPLOY — Railway

The stack is four deployables plus Postgres:

| Railway service   | root directory     | domain   | role |
|-------------------|--------------------|----------|------|
| `pg-customers`    | (Railway plugin)   | private  | customer-service's database |
| `pg-events`       | (Railway plugin)   | private  | event-handler's database |
| `customer-service`| `customer-service` | public   | UI + `/api/config` |
| `event-handler`   | `event-handler`    | public   | ingest + delivery + history |
| `mock-receiver`   | `mock-receiver`    | public   | test target + `/stats` (load testing only) |
| `loadgen`         | `loadgen`          | one-off  | fires load; not a long-running service |

Each service has a `railway.json` (Dockerfile builder) at its root, so on Railway
set the service's **Root Directory** to the module folder and it builds from that
module's `Dockerfile`. Every service listens on `$PORT` (Railway injects it).

## 1. Two independent Postgres instances

**Each area owns its own Postgres.** Add two Postgres services — one for the
customer-service, one for the event-handler. They're managed separately and can
be scaled, backed up, or replaced independently; you can hook up more later.
Nothing creates another area's database: each app just uses its instance's own
default database and runs its migrations (idempotent `CREATE TABLE IF NOT EXISTS`)
on boot. No `CREATE DATABASE` step. Pool isolation is total — the areas don't
share an instance.

## 2. customer-service — env vars

```
STORE               = postgres
DATABASE_URL        = ${{pg-customers.DATABASE_URL}}
EVENT_HANDLER_URL   = http://${{event-handler.RAILWAY_PRIVATE_DOMAIN}}:${{event-handler.PORT}}
SESSION_SECRET      = <a long random string>
ALLOW_SELF_REGISTER = true
```

## 3. event-handler — env vars

```
STORE                = postgres
DATABASE_URL         = ${{pg-events.DATABASE_URL}}
CUSTOMER_SERVICE_URL = http://${{customer-service.RAILWAY_PRIVATE_DOMAIN}}:${{customer-service.PORT}}
EH_WORKERS           = 5
EH_BACKOFF           = 3s,10s,30s,1m,2m
EH_CONFIG_REFRESH    = 5s
```

`${{service.VAR}}` are Railway variable references — `${{pg-customers.DATABASE_URL}}`
pulls that Postgres plugin's own connection string, and the private-domain/port
refs let the two apps reach each other over internal networking.

## 4. Seed data (run once, from your machine)

Seed only the customer-service's database, using its **public** Postgres proxy
URL (Railway → the `pg-customers` service → Connect). Point endpoints at the mock
receiver's public domain so the event-handler (and you) can reach it:

```bash
cd customer-service
go run ./cmd/seed \
  -database-url "postgresql://USER:PASS@PUBLIC_PGHOST:PGPORT/railway?sslmode=disable" \
  -receiver-base "https://mock-receiver-production.up.railway.app" \
  -customers 30 -noisy-id noisy -noisy-behavior ok
```

(`/railway` is the default database name the Postgres plugin ships; use whatever
`pg-customers` serves.) For the slow-endpoint scenario, seed the noisy neighbor
with `-noisy-behavior slow -slow-ms 2000`.

## 5. mock-receiver

Deploy (root dir `mock-receiver`). It needs no env, but you can set `SLOW_MS`.
Its public URL is what you pass to `-receiver-base` (step 4) and `-mock-url`
(step 6). For lower latency you may instead seed the internal URL
`http://mock-receiver.railway.internal:${{mock-receiver.PORT}}`, but then only
things inside the Railway network can read `/stats`.

## 6. Run a load / noisy-neighbor test

From your machine (or deploy `loadgen` as a one-off job):

```bash
cd loadgen
# volume flood: one customer dumps 5000 events while 30 normals send 50 each
go run . -mode noisy \
  -event-handler-url "https://event-handler-production.up.railway.app" \
  -mock-url          "https://mock-receiver-production.up.railway.app" \
  -customers 30 -noisy-id noisy -noisy-count 5000 -normal-count 50

# slow-endpoint neighbor (seed noisy with -noisy-behavior slow first)
go run . -mode slow-neighbor -event-handler-url ... -mock-url ... -customers 30
```

`loadgen` resets the mock's stats, publishes, polls `/stats`, and prints a
per-group table plus `FAIRNESS: PASS/OBSERVE` — normal customers should drain
promptly while the noisy neighbor backs up (round-robin gives each queue one item
per pass, so the flood can't starve the rest).

## Local equivalent

`docker compose -f deploy/docker-compose.yml up --build` brings up Postgres (both
DBs), both services, and the mock receiver. Then seed against localhost and run
`loadgen` at `http://localhost:8090` / `http://localhost:9099`. A scripted local
demo lives at `scripts/loadtest/run.sh`.
