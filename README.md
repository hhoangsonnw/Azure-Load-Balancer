# CloudAdapt

CloudAdapt is a **test lab for load balancing**, written in Go. A load balancer shares web requests
between several servers. This lab lets you try different ways to share them, break a server, and
watch what happens.

The lab has one proxy and three small servers called **workers**. It runs on your own computer.
Running it on Microsoft Azure is planned and not built yet.

**The main question:** is **HALB** (Hybrid Adaptive Load Balancer), a method made in this project,
better than **Least Requests** when some workers are weaker than others? The answer will be
reported even if it is "no". There are no final results yet.

![The local lab. A client sends requests to the proxy, which passes them to three workers. Prometheus collects numbers and Grafana shows them.](docs/diagrams/lab-architecture.png)

## Contents

- [Quick start](#quick-start)
- [Dependencies](#dependencies)
- [Build guide](#build-guide)
- [Lab page](#lab-page)
- [Architecture](#architecture)
- [How it works](#how-it-works)
- [Routing methods](#routing-methods)
- [Settings](#settings)
- [Monitoring](#monitoring)
- [Testing](#testing)
- [Load runs](#load-runs)
- [Status and limits](#status-and-limits)
- [Project layout](#project-layout)
- [Fix common problems](#fix-common-problems)

## Quick start

You need Git, Make, Bash, Go (1.27.4 or later), and Docker with Compose v2 (at least 8 CPUs given
to it). The first run needs internet access to download container images and Go modules.

```sh
git clone https://github.com/hhoangsonnw/Azure-Load-Balancer
cd Azure-Load-Balancer
make lab
curl -i http://127.0.0.1:18080/light
```

You should see `200`. In the first few seconds you may see `503`: no worker is ready yet.

Open the live page at [http://127.0.0.1:13000](http://127.0.0.1:13000). To control the lab from your
browser, see [Lab page](#lab-page). Stop everything with:

```sh
make lab-down
```

This also deletes the numbers that Prometheus saved.

## Dependencies

### Tools on your computer

| Tool                       | Version           | Needed for                              |
| -------------------------- | ----------------- | --------------------------------------- |
| Git                        | any recent        | Getting the code.                       |
| Docker with Compose v2     | tested 28.5 / 2.40 | The lab and load runs.                 |
| Go                         | 1.27.4 or later   | `make lab` and `make lab-down` (builds the lab lock helper), building without Docker, tests, load runs. |
| Make                       | tested 3.81       | The `make` shortcuts.                   |
| Rust (`rustc` / `cargo`)     | tested 1.90.0     | `make check`, traceability checks, and result analysis (crates pinned in `rust/Cargo.lock`). |
| Bash                       | any recent        | `make lab`, `make lab-down`, `make ui`, and the load run scripts. |
| [k6](https://k6.io)        | tested 2.4.0      | Optional: only the simple load test. Other load runs use k6 in Docker. |
| Node.js with npm           | 20.19+ or 22.12+  | Optional: only the lab page. Tested 26.10. |

The project was built and tested on a Mac with an Apple chip and Docker Desktop. Other systems are
not tested.

### Go modules

There is one direct dependency. The rest of the code uses the Go standard library.

| Module                                  | Version | Type     |
| --------------------------------------- | ------- | -------- |
| `github.com/prometheus/client_golang`   | v1.25.0 | direct   |
| `github.com/beorn7/perks`               | v1.0.1  | indirect |
| `github.com/cespare/xxhash/v2`          | v2.3.0  | indirect |
| `github.com/munnerz/goautoneg`          | v0.0.0-20191010083416-a7dc8b61c822 | indirect |
| `github.com/prometheus/client_model`    | v0.6.3  | indirect |
| `github.com/prometheus/common`          | v0.72.0 | indirect |
| `github.com/prometheus/procfs`          | v0.22.0 | indirect |
| `golang.org/x/sys`                      | v0.48.0 | indirect |
| `google.golang.org/protobuf`            | v1.36.12 | indirect |

[`go.mod`](go.mod) is the source of truth.

### Container images

Docker downloads these for you.

| Image                     | Used for                       |
| ------------------------- | ------------------------------ |
| `golang:1.27.4`           | Building the proxy and worker. |
| `prom/prometheus:v3.16.0` | Collecting numbers.            |
| `grafana/grafana:13.3.2`  | The live page.                 |
| `grafana/k6:2.4.0`        | Load runs.                     |

The final proxy and worker images start from `scratch`: they hold only the program and its settings.

## Build guide

Run every command from the repository root.

### Build with Docker

```sh
docker compose -f deploy/compose.yaml build
```

This makes `cloudadapt-proxy:local` and `cloudadapt-worker:local`. You do not need Go for this.

To build for another chip, for example an Intel or AMD server:

```sh
docker build --platform linux/amd64 -f deploy/proxy.Dockerfile  -t cloudadapt-proxy:amd64 .
docker build --platform linux/amd64 -f deploy/worker.Dockerfile -t cloudadapt-worker:amd64 .
```

### Build with Go

```sh
go mod download
go build -o bin/ ./cmd/...
```

This makes these programs in `bin/`:

| Program     | What it is                                |
| ----------- | ----------------------------------------- |
| `proxy`     | The load balancer.                        |
| `worker`    | A test server.                            |
| `runrecord` | Writes the record of each load run.       |
| `labui`     | Serves the lab page (use `make ui`).      |
| `lablock`   | Takes the shared lab lock.                |

### Build with Rust

```sh
make build-rust
```

This compiles `rust/` (`cargo build --release --manifest-path rust/Cargo.toml`) into `rust/target/release/`: `check-trace`, `pb24`–`pb27`, `pb50`–`pb52`, `pb24-cost-runs`, `pb24-lrt-runs`, and `cloudadapt-util`.

### Run without Docker

Stop the Docker lab first, because both use the same ports. Then use four terminals:

```sh
bin/worker -config config/worker.json -listen 127.0.0.1:18081
bin/worker -config config/worker.json -listen 127.0.0.1:18082
bin/worker -config config/worker.json -listen 127.0.0.1:18083
bin/proxy  -config config/proxy.json  -policy lr
```

### Start the lab

| Command | What starts | Docker CPUs |
| ------- | ----------- | ----------- |
| `docker compose -f deploy/compose.yaml up -d --build` | Proxy and three workers. Skips the lab lock. | 6 |
| `make lab` | The same, plus Prometheus, Grafana and the request record. | 8 |
| `make ui` | The lab page, for a lab that is already running. | no change |

`make lab`, `make lab-down`, `make ui`, load runs and the Docker test take one shared lock, so only
one of them uses the lab at a time. A `docker compose` command that you type yourself skips the lock:
do not use one while a run or the lab page is active.

### Check your build

```sh
make check
```

It checks code style, looks for common mistakes, runs the Go and Rust tests, and checks that the
project documents agree with each other. It passes when it ends with no error.

## Lab page

A page in your browser that shows the proxy and the three workers, and moves requests between them
as they happen. It is a local demonstration. Its numbers are not test results.

![The lab page. A traffic source sends 200 requests per second to the proxy, and Round Robin gives each of the three workers about a third. Buttons choose the routing method, and a side panel sets the traffic and counts the replies.](docs/diagrams/lab-page.png)

```sh
make lab   # start the lab first
make ui    # builds the page, then serves it until you press Ctrl-C
```

Open [http://127.0.0.1:18090](http://127.0.0.1:18090). The first `make ui` downloads the page's
packages with npm: React and React DOM, built with TypeScript and Vite
(exact versions in [`ui/package.json`](ui/package.json)).

You can:

- pick one of the seven routing methods and turn passive health on or off;
- send traffic at up to 200 requests per second (it is off when the page starts);
- stop a worker, mark it not ready, lower its CPU, or make it slow or return errors;
- reset the lab to its normal settings.

Changing the method or a worker's CPU restarts that program, so a few requests fail meanwhile.
Ctrl-C stops the traffic and releases the lab. It leaves the containers and your last settings in
place, so press **Reset lab** first, or run `make lab-down` afterwards.

> [!WARNING]
> The page listens only on your own computer and refuses requests from other websites. It does not
> protect against other programs or users on the same computer.

Limits of the page:

- At the 200 setting it sends about 181 requests per second.
- After a restart of the page server on a very large proxy log, older timeline entries can be missing.
- If Docker takes more than 1 second to list the containers, the page stops the traffic and releases
  the lab. Press **Try again**.
- If the page server is force-killed during a change, the lab stays locked until that Docker command
  ends.
- Do not delete or replace `~/.cloudadapt/lab.lock` while something holds it: a second program could
  then take the lab.

## Architecture

### System context (C4 level 1)

![C4 level 1 system context for the CloudAdapt local lab. An engineer or researcher drives curl or k6 load tools and Docker with Compose v2 against the local lab on loopback ports, reading JSON config files, holding the lab lock, and writing experiment runs. Azure is planned and not built.](docs/diagrams/c4-context.png)

### Containers and host programs (C4 level 2)

![C4 level 2 containers and host programs. make lab starts the Go proxy container on port 18080, three worker containers on ports 18081 to 18083, Prometheus on port 19090, and Grafana on port 13000 inside cloudadapt_default. Host curl or k6 sends traffic to the proxy, the web browser opens Grafana, Prometheus, or the optional host Lab UI started separately with make ui on port 18090.](docs/diagrams/c4-container.png)

### Worker failure and recovery sequence

![Failure and recovery sequence in the default lab with passive health off. When worker2 stops, requests sent before detection get 502 Bad Gateway with no retry until two consecutive /readyz probes fail every 2 seconds. worker2 is excluded while worker1 and worker3 serve 200 OK. When worker2 starts again, two /readyz passes enter the 30-second recovering state before returning to healthy; only HALB runs a 30-second slow-start ramp.](docs/diagrams/failure-sequence.png)

## How it works

1. A request arrives at the proxy.
2. The proxy looks at the path to find its **class**: `light`, `cpu` or `io`.
3. It picks one ready worker, using the method you chose.
4. It sends the request and counts it as open until the reply is done.
5. It records the result in its numbers.

The proxy never sends a request a second time.

### Health checks

The proxy asks each worker "are you ready?" every 2 seconds and waits up to 1 second.

| State        | Meaning                                                   | Gets requests? |
| ------------ | --------------------------------------------------------- | -------------- |
| `unhealthy`  | It just started, or it failed 2 checks in a row.          | No.            |
| `recovering` | It passed 2 checks in a row. This state lasts 30 seconds. | Yes.           |
| `healthy`    | It stayed good for those 30 seconds.                      | Yes.           |

### Passive health (optional)

A worker can pass its health check and still fail real requests. **Passive health** looks at real
replies to find this. It stops normal requests to a worker that keeps failing, and later sends one
test request. If that works, the worker comes back.

It is built and tested, but **off** in the lab, because its three numbers still need trial runs.

## Routing methods

| `-policy`      | Name                          | How it picks a worker                                    |
| -------------- | ----------------------------- | -------------------------------------------------------- |
| `rr` (default) | Round Robin                   | Each worker in turn.                                     |
| `wrr`          | Weighted Round Robin          | In turn, but stronger workers get more.                  |
| `lr`           | Least Requests                | The one with the fewest open requests. The one to beat.  |
| `lrt`          | Least Response Time           | The one with the fastest recent replies.                 |
| `lrt-decay`    | Least Response Time, with decay | Like `lrt`, but tries an unused worker again. Needs an `lrt_decay` setting. |
| `p2c`          | Power of two choices          | Looks at two workers and takes the less busy one.        |
| `halb`         | Hybrid Adaptive Load Balancer | Uses CPU, delay, open requests and errors.               |

Change the method in the lab:

```sh
POLICY=lr make lab
```

## Settings

Settings come from JSON files and command options.

| File                        | Used by                                     |
| --------------------------- | ------------------------------------------- |
| `config/proxy.compose.json` | The proxy in the lab.                       |
| `config/proxy.json`         | The proxy when you run it without Docker.   |
| `config/worker.json`        | The workers: reply sizes and amount of work. |

### Proxy options

| Option            | Lab variable     | Default           | What it does |
| ----------------- | ---------------- | ----------------- | ------------ |
| `-config`         | none             | none, required    | Names the settings file. |
| `-listen`         | none             | from the file     | Sets the address to listen on. |
| `-policy`         | `POLICY`         | `rr`              | Sets the routing method. |
| `-seed`           | `SEED`           | `1`               | Sets the random start for `p2c` and `halb`. |
| `-assignment-log` | `ASSIGNMENT_LOG` | `false`           | Writes one line per request. `make lab` turns it on. |

### Keys in the proxy file

| Key              | What it sets |
| ---------------- | ------------ |
| `backends`       | The workers: `name`, `url`, and `weight` for `wrr` (default 1). |
| `routes`         | Which path belongs to which class. |
| `halb`           | Reference delay per class and capacity. Required for `halb`. The lab values are **not calibrated**; the calibrated ones are in `config/frozen/`. |
| `lrt_ewma_alpha` | How fast `lrt` forgets old reply times (default 0.2). |
| `lrt_decay`      | `{"idle_ms": <time unused before the worker is tried again>}`. Required for `lrt-decay`; the lab files do not set it. |
| `passive_health` | `consecutive_failures`, `cooldown_ms` and `max_ejected`. All three are required; see `config/proxy.passive-sample.json`. |
| `server`         | Time and size limits for clients. |
| `transport`      | Time limits for workers. |

### Time and size limits in the lab

| Limit                                                   | Value          |
| ------------------------------------------------------- | -------------- |
| Time to read the request headers.                       | 5 s            |
| Time to read the whole request.                         | 10 s           |
| Time to write the reply.                                | 30 s           |
| Time a quiet client link stays open.                    | 60 s           |
| Time to connect to a worker.                            | 1 s            |
| Time to wait for a worker to start its reply.           | 10 s           |
| Total time to wait on a worker (`forward_deadline_ms`). | 15 s           |
| Spare links kept to each worker.                        | 100, for 30 s  |
| Largest request body.                                   | 1 MiB          |

The proxy refuses a settings file unless the wait for a reply to start is shorter than the total
wait, and the read time plus the total wait is shorter than the write time.

### Replies from the proxy

| What happens                                           | Reply            |
| ------------------------------------------------------ | ---------------- |
| The path has no class.                                 | `404`            |
| The request body is too large.                         | `413`            |
| The request body cannot be read.                       | `400`            |
| No worker is ready.                                    | `503`            |
| The worker cannot be reached, or is too slow to start. | `502`            |
| The reply is not done at the total time limit.         | The link is cut. |

### Worker pages

| Path       | What it does                                             |
| ---------- | -------------------------------------------------------- |
| `/light`   | Sends a small reply of 256 bytes.                        |
| `/cpu`     | Does fixed CPU work, then sends 1 KiB.                   |
| `/io`      | Waits 20 ms, then sends 512 bytes.                       |
| `/healthz` | Says the program is alive.                               |
| `/readyz`  | Says the worker is ready. It fails when you set a fault. |
| `/metrics` | Gives numbers to Prometheus.                             |

## Monitoring

| Tool          | Address                          | Use it to                               |
| ------------- | -------------------------------- | --------------------------------------- |
| Grafana       | http://127.0.0.1:13000           | See the live page. No login needed.     |
| Prometheus    | http://127.0.0.1:19090/targets   | Check that all four targets are up.     |
| Proxy numbers | http://127.0.0.1:18080/metrics   | See the raw values.                     |

This is the live page while `worker2` is stopped and started again:

![Dashboard while worker2 is stopped and started again](observability/evidence/pb18-dashboard.png)

`worker2` drops to zero requests, the others take its share, a few requests fail, and its state goes
red, yellow, then green.

| Value                            | Meaning                                           |
| -------------------------------- | ------------------------------------------------- |
| `proxy_requests_total`           | Counts requests by worker, class and reply code.  |
| `proxy_request_duration_seconds` | Time spent on each request.                       |
| `proxy_routing_decisions_total`  | How often each worker was chosen.                 |
| `proxy_backend_state`            | `0` unhealthy, `1` recovering, `2` healthy.       |

Read the request record (times are in UTC):

```sh
# last 5 requests
docker compose -f deploy/compose.yaml logs --no-log-prefix --tail 5 proxy

# each change in worker state
docker compose -f deploy/compose.yaml logs --no-log-prefix proxy | grep readiness
```

> [!WARNING]
> Grafana keeps its default admin password. The lab only listens on your own computer. Do not open
> these ports to a network.

## Testing

| Question                             | Command                                        |
| ------------------------------------ | ---------------------------------------------- |
| Is the code correct?                 | `make check`                                   |
| Do tasks share data safely?          | `go test -race ./...`                          |
| Does one part work?                  | `go test ./internal/router/...` (or `./internal/health/...`, `./internal/metrics/...`, `./cmd/worker/...`) |
| Is a stopped worker removed in time? | `ASSIGNMENT_LOG=true make test-integration`    |

The last one needs Docker. It stops `worker2` under load and passes if the proxy stops using it
within 5 seconds. The lab keeps running afterwards.

### Watch a failure happen

1. Run `make lab`, wait about 35 seconds, and open the live page.
2. In one terminal, send traffic (Ctrl-C to stop):
   ```sh
   while true; do for p in light cpu io; do curl -s -o /dev/null http://127.0.0.1:18080/$p; sleep 0.05; done; done
   ```
3. In another, stop a worker, watch for 20 seconds, then start it again:
   ```sh
   docker compose -f deploy/compose.yaml stop worker2
   docker compose -f deploy/compose.yaml start worker2
   ```

### Set a fault without stopping a worker

```sh
docker kill -s USR1 cloudadapt-worker1-1   # worker says "not ready"
sleep 5
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18081/readyz   # 503
docker kill -s USR2 cloudadapt-worker1-1   # remove the fault
```

`docker kill -s` only sends a signal. The worker does not stop.

## Load runs

### Simple load

Needs k6 on your computer and a running lab.

```sh
k6 run -e RATE=20 -e DURATION=30s -e VUS=10 experiments/k6/light.js
```

Check that `dropped_iterations` is zero before you read the times.

### Measured run

A measured run starts a fresh lab, warms it up, measures, saves the files and stops the lab.

Before you run:

1. Close the lab page, then stop the lab and monitoring: `make lab-down`
2. Commit your changes to code, settings and scripts, or the run is invalid.
3. Give Docker 8 CPUs and 8 GiB of memory. Close heavy apps.

```sh
RATE=200 DURATION=60s VUS=50 experiments/pilot.sh my-run-1
tail -1 results/runs.csv
```

Use each run name once. You can also set `POLICY`, `SEED`, `SCENARIO` and `WARMUP` (30s to 60s).
For a weaker `worker1` with a mixed load, add `WEAK=a MIX=e04`
(see [ADR-10](docs/adr/ADR-10-weak-worker-emulation.md)).

Read `run_valid` first. A run is invalid if the load tool used over 80% of its CPUs, more than 1% of
requests were dropped, fewer than 10,000 requests worked after warm-up, something was not
committed, or the run was stopped. The `invalid_reason` column says why. Raw files go to
`results/raw/<name>/`. Do not edit them. All rules are in
[`experiments/README.md`](experiments/README.md).

## Status and limits

| Part                                            | State |
| ----------------------------------------------- | ----- |
| Proxy, workers, health checks, routing methods. | Built. |
| Load runs that check their own quality.         | Built. |
| Live page and request record.                   | Built. |
| Lab page to watch and control the local lab.    | Built. |
| Passive health.                                 | Built; off in the lab, on in the fixed test settings. |
| HALB.                                           | Built, calibrated and tested; it did not beat Least Requests ([write-up](docs/writeup/v0.1.0-when-does-least-requests-beat-my-heuristic.md)). |
| Fixed settings for the experiments.             | Done, in `config/frozen/` ([guide](experiments/README.md#frozen-configurations)). |
| Local experiments E01 to E07.                   | Done; results and dataset in the [write-up](docs/writeup/v0.1.0-when-does-least-requests-beat-my-heuristic.md). |
| Azure.                                          | Not built. |

The test loads are chosen. For example, the mixed-work run (E04) sends 2,400 requests per second, and
the run with one weaker worker (E05) sends 2,940. Test runs use 200 virtual users
([amendment](docs/research/2026-12-08-pb24-amendment.md)).

Version 0.1.0 is the first release: the local results, the [dataset](results/raw/MANIFEST-v0.1.0.txt) and the
[write-up](docs/writeup/v0.1.0-when-does-least-requests-beat-my-heuristic.md). Next: test on Azure. A redesign of HALB is
studied separately and does not change this release. The full list is in the [product backlog](docs/agent/04_Product_Backlog.md).

Known limits:

- With passive health off, a worker that passes its health check but fails requests still gets
  traffic. `lrt` and `lrt-decay` can keep picking it.
- `lrt` does not try a slow worker again to see if it got faster.
- With passive health on, a worker is not blamed for some uploads that cannot finish.
- HALB's capacity value (29 units) was measured on a second try, after the first gave no value. It
  shifts with the test's starting delay, and a half-speed worker is given the same value.
- The live page does not show passive health state or the times of faults.
- The evaluation runs are `results/raw/pb25eval*` to `pb29eval*`, listed with checksums in
  `results/raw/MANIFEST-v0.1.0.txt`. Every other file in `results/` is from learning, checking and trial runs, **not** final results.

This project will not add machine learning to routing, Kubernetes, a promise of uptime, real user
data or automatic retries.

## Project layout

| Path            | What is inside |
| --------------- | -------------- |
| `cmd`           | The `proxy`, `worker`, `runrecord`, `labui` and `lablock` programs. |
| `internal`      | Routing, health checks, numbers, run rules and the lab page's server. |
| `ui`            | The lab page (React and TypeScript). |
| `config`        | JSON settings. `config/frozen` is fixed for the experiments. |
| `deploy`        | Docker files and Prometheus settings. |
| `experiments`   | Load scripts and pilot/climb helpers. |
| `results`       | Run records and raw files. |
| `observability` | Live page file, Grafana setup and pictures. |
| `docs`          | Design, decisions, research, diagrams and task list. |
| `rust`          | Traceability checks, campaign drivers, and result analysis (Rust). |

New to the code? Start at `cmd/proxy/main.go`, then read `internal/router/proxy.go`.

## Fix common problems

| Problem                           | Fix |
| --------------------------------- | --- |
| Docker shows an error about CPUs. | Give Docker 8 CPUs, or start without monitoring. |
| A port is already in use.         | Free ports 18080 to 18083, 19090 and 13000. |
| Every request gets `503`.         | Wait a few seconds, then run `docker compose -f deploy/compose.yaml ps -a`. |
| The graphs are empty.             | Send traffic, and show a longer time range. |
| A run name is refused.            | Pick a new one. |
| `lab is locked by …`              | Close the lab page, or wait for the named run to end. |
| A run cannot get the pilot lock.  | Check that no run is active, then remove `results/raw/.pilot-lock`. |

## License

MIT. See [LICENSE](LICENSE).
