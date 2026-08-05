# Test scenarios (run against your Railway deploy)

These run against a **deployed** stack — nothing starts locally. You give the
three public URLs, pick a scenario, and it seeds customers through the
customer-service UI, fires load at the event-handler, and reads results from the
mock receiver's `/stats`.

## Prereqs

- All three services deployed and reachable (see [`../../docs/DEPLOY.md`](../../docs/DEPLOY.md)):
  `customer-service`, `event-handler`, `mock-receiver`.
- The event-handler's `CUSTOMER_SERVICE_URL` points at the customer-service, and
  it can reach the mock receiver at the `MOCK_URL` you use below (public URL is
  simplest — the seeded endpoint URLs are what it POSTs to).
- Go installed locally (the load generator runs from your machine via `go run`).
- `python3` locally is optional (only used to pretty-print the neighbor's
  auto-disable status).

```bash
export CS_URL=https://customer-service-prod.up.railway.app
export EH_URL=https://event-handler-prod.up.railway.app
export MOCK_URL=https://mock-receiver-prod.up.railway.app
```

`REFRESH_WAIT` (3rd arg, default 7s) must exceed the event-handler's
`EH_CONFIG_REFRESH` so freshly-seeded customers are in its snapshot before load —
otherwise late filtering (D-009) drops their first events. Default deploy uses
`EH_CONFIG_REFRESH=5s`, so 7s is safe.

## Scenarios

```bash
./scripts/scenarios/run.sh <scenario> [N=20] [REFRESH_WAIT=7]
```

| scenario | setup | what it proves | success looks like |
|---|---|---|---|
| `baseline` | N normals + noisy, all `/ok`, uniform load | everything delivers; throughput baseline | every customer `delivered == published`; `FAIRNESS: PASS` |
| `noisy-volume` | noisy floods `/ok` (5000) while N normals send 25 each | volume fairness — a flood can't starve the rest | normals drain in a small fraction of the noisy drain; `FAIRNESS: PASS` |
| `slow-neighbor` | noisy on `/slow` (2s), normals `/ok` | a slow endpoint ties up only its own worker | normals `delivered == published` with **small** drain while noisy lags; neighbor status printed |
| `failing-neighbor` | noisy on `/err` (500), normals `/ok` | neighbor backs off + **auto-disables**; others unaffected | normals fully delivered; **noisy `deliver=false`** with a `disabled_reason` (printed) |
| `flaky` | endpoints flap 500/200 (`/flaky`) | bounded retries + self-healing recovery | most events eventually delivered after retries; few/no permanent suspends |
| `mixed` | ~30% of normals on `/err`, rest `/ok`, noisy `/slow` | realistic blend under load | healthy normals fully delivered & prompt; failing ones auto-disable; the fleet keeps flowing |

> **Reading the verdict.** `FAIRNESS: PASS/OBSERVE` compares the normal group's
> drain time to the noisy customer's. It's the right signal for `baseline` and
> `noisy-volume`. For `slow-neighbor`, `failing-neighbor`, and `mixed`, the noisy
> customer is *supposed* to lag or fail, so the token may read `OBSERVE` — there
> the success signal is the **per-group table** (normals `delivered == published`,
> small normal drain) plus the printed **neighbor auto-disable** status. That's a
> pass for those scenarios.

## Examples

```bash
# 30-customer volume flood — the headline noisy-neighbor test
./scripts/scenarios/run.sh noisy-volume 30

# one failing neighbor must not drag down 20 healthy customers
./scripts/scenarios/run.sh failing-neighbor 20

# realistic mixed fleet, 25 customers
./scripts/scenarios/run.sh mixed 25
```

To inspect what the receiver actually got at any time: `curl $MOCK_URL/stats`.
To reset counters between manual runs: `curl -XPOST $MOCK_URL/reset` (the load
generator already resets at the start of each run).
