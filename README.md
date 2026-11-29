# CloudAdapt

A pluggable L7 load-balancing **testbed**: one Go reverse proxy, six routing policies, and three
workers, compared under controlled, seeded load. It runs locally with Docker first, then on
Microsoft Azure.

The question it tests: does **HALB** (Hybrid Adaptive Load Balancer), a request-class-aware
scoring policy, beat the strongest simple baseline, **Least Requests**, when workers have unequal
capacity? A null or negative result will be reported too.

> Status: Phase 1 (local) in progress. Nothing is benchmarked yet, and no performance claim is made.

## Policies

| Policy | Idea |
|---|---|
| Round Robin | Cycle over eligible workers |
| Smooth weighted RR | Fixed capacity weights |
| Least Requests | Fewest in-flight requests (main baseline) |
| Least Response Time | Lowest smoothed latency |
| Power of two choices | Sample two, pick the one with fewer in-flight requests |
| HALB | Sample two, score CPU, latency, active work and errors per request class |

## Progress

| Step | State |
|---|---|
| Toolchain recorded (Go, Docker, Compose, k6) | done |
| Repo skeleton, `make check` | done |
| Verified that `ReverseProxy.ServeHTTP` returns after the body is copied | done |
| Worker workload API: `/light`, `/cpu`, `/io`, request IDs, JSON config | done |
| Worker `/healthz`, `/readyz`, `/metrics`, signal-only fault flag | done |
| Docker image and three-worker Compose lab | done |
| Proxy core: registry, health checks, Round Robin, active-work accounting | done |
| Lab failover check: after a worker is stopped, client requests stop failing within 5 s (`make test-integration`, needs Docker); which worker each request went to is recorded later, with monitoring | done |
| Baselines, k6 runs, HALB, Prometheus/Grafana, local experiments | planned (v0.1) |
| Azure VM Scale Set validation | planned (v0.2) |

## Requirements

- Go 1.27.4 or later
- Docker Desktop with Compose v2
- k6 (load generator)
- Python 3 (trace check)

## Quick start

Start the proxy and the three lab workers:

```sh
docker compose -f deploy/compose.yaml up -d --build
```

You can choose the routing policy: values are `rr` (default, Round Robin), `wrr` (smooth weighted Round Robin), `lr` (Least Requests), `lrt` (Least Response Time), and `p2c` (power of two choices). Weights come from an optional "weight" per backend in the proxy config (omitted means 1). Least Response Time's smoothing factor is the optional "lrt_ewma_alpha" in the proxy config (default 0.2). The p2c random seed is set with `-seed` on the host or `SEED=` for Compose (default 1).

In Compose:

```sh
POLICY=lr docker compose -f deploy/compose.yaml up -d --build
```

To run the proxy on the host instead, stop the Compose proxy first (both use `127.0.0.1:18080`):

```sh
docker compose -f deploy/compose.yaml stop proxy
go run ./cmd/proxy -config config/proxy.json -policy lr
```

From a second terminal:

```sh
curl -i http://127.0.0.1:18080/light
curl -i http://127.0.0.1:18080/cpu
curl -i http://127.0.0.1:18080/io
```

Backends become eligible about 2 to 4 seconds after the proxy starts (about 2 seconds when the workers are already running), and workload routes return HTTP 503 while no backend is eligible.

### Standalone worker

Coming in v0.1: `make lab` will start the proxy, three workers, Prometheus and Grafana.

To run one worker on its own, stop the proxy first. This example uses the proxy's lab port, 18080.

```sh
go run ./cmd/worker -config config/worker.json -listen 127.0.0.1:18080
```

From a second terminal:

```sh
curl -i http://127.0.0.1:18080/light   # 256-byte body, X-Request-ID header
curl -i http://127.0.0.1:18080/cpu     # fixed CPU work, same 1 KiB body every time
curl -i http://127.0.0.1:18080/io      # fixed 20 ms wait, 512-byte body
```

The sizes, CPU rounds and wait time are starting values in `config/worker.json`; they are
calibrated in pilot runs before any evaluation.

With the worker running, check liveness, routing readiness, and Prometheus metrics.
Set `pid` to the worker process ID or `container` to its Docker name before sending signals.

```sh
curl -i http://127.0.0.1:18080/healthz
curl -i http://127.0.0.1:18080/readyz
curl http://127.0.0.1:18080/metrics

kill -USR1 "$pid"                   # make /readyz return 503
kill -USR2 "$pid"                   # restore /readyz to 200
docker kill -s USR1 "$container"     # set the fault in Docker
docker kill -s USR2 "$container"     # clear it in Docker
```

The ports are fixed: proxy 18080, workers 18081–18083, Prometheus 19090 and Grafana 13000, all on 127.0.0.1.

Run the lab:

```sh
docker compose -f deploy/compose.yaml up -d --build
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18081/healthz
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18082/healthz
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18083/healthz

docker kill -s USR1 cloudadapt-worker1-1    # fail /readyz on worker1
docker compose -f deploy/compose.yaml down
```

## Development

```sh
make check                # gofmt, go vet, go test, trace check
go test -race ./...       # tests with the race detector
```

## Repository layout

```text
cmd/proxy  cmd/worker               binaries
internal/  router health discovery metrics
config/  deploy/  observability/    configuration, Compose, dashboards
experiments/k6  experiments/analysis   load scripts, notebook
infra/terraform/                    Azure roots (Phase 2)
results/                            run records and raw data
docs/blueprint/                     design blueprint
docs/agent/                         requirements, backlog, evidence log
docs/adr/                           architecture decision records
```

## Out of scope

No machine learning in routing, no Kubernetes, no production SLA, no real user data, no
automatic request retries.

## License

MIT, see [LICENSE](LICENSE).
