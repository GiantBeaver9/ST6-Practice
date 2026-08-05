# DEPLOY — Railway

The stack is four deployables plus Postgres:

| Railway service   | root directory     | domain   | role |
|-------------------|--------------------|----------|------|
| `Postgres`        | (Railway plugin)   | private  | hosts both databases |
| `customer-service`| `customer-service` | public   | UI + `/api/config` (DB #1) |
| `event-handler`   | `event-handler`    | public   | ingest + delivery + history (DB #2) |
| `mock-receiver`   | `mock-receiver`    | public   | test target + `/stats` (load testing only) |
| `loadgen`         | `loadgen`          | one-off  | fires load; not a long-running service |

Each service has a `railway.json` (Dockerfile builder) at its root, so on Railway
set the service's **Root Directory** to the module folder and it builds from that
module's `Dockerfile`. Every service listens on `$PORT` (Railway injects it).

## 1. Postgres + the two databases

Add a **Postgres** service. Default topology is **one instance, two databases**
— pool isolation still holds because each service dials its own database with its
own `pgxpool`, so one service draining its pool never touches the other's slots.

Create the two databases once. Either run the seeder with `-create-databases`
(step 4), or from Railway's Postgres "Connect" shell:

```sql
CREATE DATABASE webhook_customers;
CREATE DATABASE webhook_events;
```

> **Two-instance alternative (stronger isolation, ~2× cost):** add two Postgres
> services and point each app's `DATABASE_URL` at its own. Skip
> `-create-databases`; each plugin already ships a default database.

## 2. customer-service — env vars

```
STORE               = postgres
DATABASE_URL        = postgresql://${{Postgres.PGUSER}}:${{Postgres.PGPASSWORD}}@${{Postgres.RAILWAY_PRIVATE_DOMAIN}}:5432/webhook_customers?sslmode=disable
EVENT_HANDLER_URL   = http://${{event-handler.RAILWAY_PRIVATE_DOMAIN}}:${{event-handler.PORT}}
SESSION_SECRET      = <a long random string>
ALLOW_SELF_REGISTER = true
```

## 3. event-handler — env vars

```
STORE                = postgres
DATABASE_URL         = postgresql://${{Postgres.PGUSER}}:${{Postgres.PGPASSWORD}}@${{Postgres.RAILWAY_PRIVATE_DOMAIN}}:5432/webhook_events?sslmode=disable
CUSTOMER_SERVICE_URL = http://${{customer-service.RAILWAY_PRIVATE_DOMAIN}}:${{customer-service.PORT}}
EH_WORKERS           = 5
EH_BACKOFF           = 3s,10s,30s,1m,2m
EH_CONFIG_REFRESH    = 5s
```

`${{service.VAR}}` are Railway variable references — they let one service read
another's private domain and port for internal networking. Both apps run
migrations (idempotent `CREATE TABLE IF NOT EXISTS`) on boot, so no manual schema
step is needed once the databases exist.

## 4. Seed data (run once, from your machine)

Railway exposes a **public** Postgres proxy (host + port) — use it as the admin
URL to create the databases and seed. Point endpoints at the mock receiver's
public domain so the event-handler (and you) can reach it:

```bash
cd customer-service
go run ./cmd/seed \
  -create-databases \
  -admin-url   "postgresql://USER:PASS@PUBLIC_PGHOST:PGPORT/railway?sslmode=disable" \
  -database-url "postgresql://USER:PASS@PUBLIC_PGHOST:PGPORT/webhook_customers?sslmode=disable" \
  -receiver-base "https://mock-receiver-production.up.railway.app" \
  -customers 30 -noisy-id noisy -noisy-behavior ok
```

For the slow-endpoint scenario, seed the noisy neighbor with `-noisy-behavior slow -slow-ms 2000`.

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
