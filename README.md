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
| Round Robin | Cycle over healthy workers |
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
| Worker API, proxy core, health checks, Round Robin | next |
| Baselines, k6 runs, HALB, Prometheus/Grafana, local experiments | planned (v0.1) |
| Azure VM Scale Set validation | planned (v0.2) |

## Requirements

- Go 1.27.4 or later
- Docker Desktop with Compose v2
- k6 (load generator)
- Python 3 (trace check)

## Quick start

Coming in v0.1: `make lab` will start the proxy, three workers, Prometheus and Grafana.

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
