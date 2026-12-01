# CloudAdapt

A **testbed for HTTP load-balancing policies**, written in Go: one L7 reverse proxy with pluggable
routing policies, three workers, and seeded load. It runs locally in Docker first, then on
Microsoft Azure. It is a study tool, not a business application or a production load balancer.

**The question:** does **HALB** (Hybrid Adaptive Load Balancer), a request-class-aware scoring
policy, beat the strongest simple baseline, **Least Requests**, when workers have unequal capacity?
A null or negative result will be reported too.

> **Status:** Phase 1 (local) in progress. HALB is not built yet. There are no evaluation results,
> and this repository makes no performance claim.

## How it works

```mermaid
flowchart LR
    client["Client or k6"] -->|HTTP| proxy["Go reverse proxy<br/>127.0.0.1:18080"]
    proxy --> w1["worker1<br/>:18081"]
    proxy --> w2["worker2<br/>:18082"]
    proxy --> w3["worker3<br/>:18083"]
    proxy -. "GET /readyz every 2 s" .-> w1 & w2 & w3
```

Each request path belongs to a **class** (`light`, `cpu` or `io`). The proxy picks an eligible
worker with the chosen policy and counts the request as active work until the reply is finished.
A worker becomes eligible after 2 successful readiness probes in a row and stops receiving new
requests after 2 failures (probe timeout 1 s).

## Quick start

Requirements:

- Docker with Compose v2, with **at least 6 CPUs** assigned (the Compose file pins services to CPUs
  0–5), or **8** for `make lab`, whose monitoring uses CPUs 6 and 7
- Go 1.27.4 or later, for running on the host, tests and experiments
- Python 3 and git, for `make check` and experiments

Developed and tested on macOS (Apple silicon) with Docker Desktop.

```sh
git clone https://github.com/hhoangsonnw/Azure-Load-Balancer
cd Azure-Load-Balancer
docker compose -f deploy/compose.yaml up -d --build

curl -i http://127.0.0.1:18080/light
curl -i http://127.0.0.1:18080/cpu
curl -i http://127.0.0.1:18080/io
```

Workers need a few seconds to become eligible. Until then the proxy answers `503`.

Stop the lab with `docker compose -f deploy/compose.yaml down`.

## Monitoring

`make lab` starts the lab with Prometheus and Grafana, and switches on the proxy's record of which
worker each request went to:

| What | Where |
|---|---|
| Dashboard (no login, read-only) | <http://127.0.0.1:13000> |
| Prometheus, scraping every 2 s | <http://127.0.0.1:19090> (Status, then Targets) |
| Proxy metrics | <http://127.0.0.1:18080/metrics> |
| Assignment record, one JSON line per request | `docker compose -f deploy/compose.yaml logs proxy` |

Stop it with `docker compose -f deploy/compose.yaml --profile monitoring down`. The record is off by
default (`-assignment-log`, or `ASSIGNMENT_LOG=true` for Compose), and monitoring is not part of a
pilot run. The "Fallback rate" panel stays empty until HALB exists.

![Dashboard while one worker is stopped and restarted](observability/evidence/pb18-dashboard.png)

## Routing policies

| `-policy` | Policy | How it picks a worker |
|---|---|---|
| `rr` (default) | Round Robin | Cycles over eligible workers |
| `wrr` | Smooth weighted Round Robin | Fixed capacity weights (`weight` per backend, default 1) |
| `lr` | Least Requests (main baseline) | Fewest in-flight requests, ties rotate |
| `lrt` | Least Response Time | Lowest smoothed latency per worker and class; unmeasured counts as fastest |
| `p2c` | Power of two choices | Samples two workers, takes the one with fewer in-flight requests |
| — | HALB (**planned**) | Samples two and scores CPU, latency, active work and errors per class |

Choose a policy for the lab:

```sh
POLICY=lr docker compose -f deploy/compose.yaml up -d --build
```

Or run the proxy on the host (stop the Compose proxy first, because both use port 18080):

```sh
docker compose -f deploy/compose.yaml stop proxy
go run ./cmd/proxy -config config/proxy.json -policy lr
```

`p2c` takes a random seed (`-seed`, or `SEED=` with Compose; default 1). `lrt` takes an optional
`lrt_ewma_alpha` in the proxy config (default 0.2).

## Proxy behaviour

| Situation | Result |
|---|---|
| Path with no class | `404` |
| Request body over 1 MiB | `413` |
| Unreadable chunked body | `400` |
| No eligible worker | `503` |
| Worker unreachable, or no reply headers in time | `502` |
| Reply still unfinished at the forwarding deadline | Connection is cut |

The proxy never retries a request.

Settings are JSON (`config/proxy.json`; `config/proxy.compose.json` for the lab). Defaults used
there:

| Setting | Value |
|---|---|
| Server read header / read / write / idle timeout | 5 s / 10 s / 30 s / 60 s |
| Upstream dial / response header timeout | 1 s / 10 s |
| Forwarding deadline (`forward_deadline_ms`) | 15 s |
| Idle upstream connections per worker / idle timeout | 100 / 30 s |

A config is rejected unless `response header timeout < forwarding deadline` and
`read timeout + forwarding deadline < write timeout`. The deadline limits waiting on the worker; a
stalled client upload is still ended by the read timeout, and an unread download by the write timeout.

## Workers and faults

| Endpoint | Behaviour |
|---|---|
| `/light` | 256-byte reply |
| `/cpu` | Fixed CPU work, 1 KiB reply |
| `/io` | 20 ms wait, 512-byte reply |
| `/healthz` | Liveness, always `200` |
| `/readyz` | `200`, or `503` while the fault flag is set |
| `/metrics` | Prometheus metrics |

Sizes and work are starting values in `config/worker.json`. The fault flag is set only by Unix
signals:

```sh
docker kill -s USR1 cloudadapt-worker1-1   # /readyz returns 503; the proxy takes worker1 out
docker kill -s USR2 cloudadapt-worker1-1   # restore
docker compose -f deploy/compose.yaml stop worker2   # or stop a worker outright
```

## Experiments

```sh
RATE=200 DURATION=60s VUS=50 experiments/pilot.sh my-first-run
```

The script recreates the lab, runs k6 inside Compose, saves raw output to `results/raw/<name>/` and
appends one row to `results/runs.csv`. A run name is used once. A run is marked invalid if the load
generator was overloaded, too many requests were dropped, or code or config had uncommitted
changes. See [`experiments/README.md`](experiments/README.md) for the full procedure and rules.

Everything under `results/` so far is learning, verification or pilot data. None of it is an
evaluation result.

## Development

```sh
make check              # gofmt, go vet, go test, requirement trace check
go test -race ./...     # tests with the race detector
make test-integration   # needs Docker: stops a worker and checks the proxy takes it out
```

`make test-integration` leaves the lab running.

## Repository layout

```text
cmd/                  proxy, worker, runrecord (writes run records)
internal/             router, health, runrecord
config/  deploy/      JSON config; Dockerfiles and Compose files
experiments/          pilot script, k6 scripts, result reading
results/              run records and raw data
docs/blueprint/       design blueprint (the plan, not all built)
docs/adr/             architecture decision records
docs/agent/           requirements, backlog, evidence log
infra/terraform/      Azure infrastructure (Phase 2, empty)
observability/        Grafana dashboard, setup files and evidence
```

## Known limitations

- A worker that passes `/readyz` but fails requests stays in rotation in the lab. Passive failure
  detection is built, but the lab configs have no `passive_health` block yet (its values come from
  pilots).
- Without passive health, `lrt` can keep preferring a worker that only fails. With or without it,
  `lrt` does not remeasure a worker that once looked slow. Do not treat its results as a final
  baseline.
- Dashboard numbers are for watching the lab. Experiment results come from k6 run records.
- Everything runs locally; nothing has been validated on Azure by this code.

## Roadmap

1. Passive failure detection pilots
2. HALB
3. Calibration, then the frozen local evaluation runs
4. v0.1: local results and write-up
5. v0.2: validation on an Azure VM Scale Set

Progress is tracked in [`docs/agent/04_Product_Backlog.md`](docs/agent/04_Product_Backlog.md).

## Out of scope

No machine learning in routing, no Kubernetes, no production SLA, no real user data, no automatic
request retries.

## License

MIT, see [LICENSE](LICENSE).
