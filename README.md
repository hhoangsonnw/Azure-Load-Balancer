# CloudAdapt

CloudAdapt is a **test lab for load balancing**, written in Go. A load balancer shares web requests
between several servers. In this lab you can try different ways to share them. You can also break a
server and see what happens.

The lab has one proxy and three small servers called **workers**. It runs on your own computer with
Docker. Later it will also run on Microsoft Azure.

**The main question:** is **HALB** (Hybrid Adaptive Load Balancer) better than the best simple
method, **Least Requests**, when some workers are weaker than others? HALB is a new method in this
project. We will report the answer even if it is "no".

## What you get

- A Go proxy that you can read, run and change.
- Six routing methods. You switch between them with one setting.
- Health checks that take a broken worker out of use.
- A live page that shows request rate, speed, errors and worker state.
- A load test tool that marks bad runs as invalid.
- Tests for each rule, from small code tests to a real failure test.

## Contents

- [See it run](#see-it-run)
- [How it works](#how-it-works)
- [Install and run](#install-and-run)
- [Choose a routing method](#choose-a-routing-method)
- [Settings](#settings)
- [Monitoring](#monitoring)
- [Test guides](#test-guides)
- [Experiments](#experiments)
- [Status and next steps](#status-and-next-steps)
- [Known limits](#known-limits)
- [Your computer](#your-computer)
- [Find your way around](#find-your-way-around)
- [Fix common problems](#fix-common-problems)

## See it run

This is the dashboard while one worker is stopped and then started again.

![Dashboard while worker2 is stopped and started again](observability/evidence/pb18-dashboard.png)

Read it like this:

1. **Request rate.** `worker2` drops to zero. The other two workers take its share.
2. **Errors.** A few requests fail right after the stop.
3. **Backend state.** `worker2` turns red, then yellow, then green.
4. **Event markers.** Each orange line shows a change in worker state.
5. **Fallback rate.** It is empty in this picture because the run did not use HALB. For HALB runs, it shows the share of HALB routing decisions that used the fallback.

A tool called Prometheus collects the numbers. All four targets are up in this picture.

![Prometheus page that shows the proxy and three workers as up](observability/evidence/pb18-prometheus-targets.png)

The proxy can also write down which worker got each request, and when. Here is a real
[record from a failure test](observability/evidence/pb18-ac09-assignments.txt).

## How it works

![The local lab. A client sends requests to the proxy, which passes them to three workers. Prometheus collects numbers and Grafana shows them.](docs/diagrams/lab-architecture.png)

1. A request arrives at the proxy.
2. The proxy looks at the path to find its **class**: `light`, `cpu` or `io`.
3. It picks one worker that is ready, using the method you chose.
4. It sends the request. It counts the request as open until the reply is done.
5. It records the result in its numbers.

The proxy never sends a request a second time.

### Health checks

The proxy asks each worker "are you ready?" every 2 seconds. It waits up to 1 second.


| State        | Meaning                                                   | Gets requests? |
| ------------ | --------------------------------------------------------- | -------------- |
| `unhealthy`  | It just started, or it failed 2 checks in a row.          | No.            |
| `recovering` | It passed 2 checks in a row. This state lasts 30 seconds. | Yes.           |
| `healthy`    | It stayed good for those 30 seconds.                      | Yes.           |


### Passive health (optional)

A worker can pass its health check and still fail real requests. **Passive health** looks at real
replies to find this. It stops normal requests to a worker that keeps failing. After a wait, it
sends one test request. If that works, the worker comes back.

> [!NOTE]
> This part is built and tested, but it is **off** in the lab. Its three numbers must come from
> trial runs first.

## Install and run

### You need

- Docker with Compose v2. Give it **6 CPUs** or more. The live page needs **8 CPUs**.
- Git.
- Go 1.27.4 or later, for tests and load runs.
- Python 3, for `make check`.
- k6, only for the simple load test. Other load runs use k6 inside Docker.

### Start the lab

```sh
git clone https://github.com/hhoangsonnw/Azure-Load-Balancer
cd Azure-Load-Balancer
make lab
```

`make lab` builds and starts the proxy, three workers, Prometheus and Grafana. Grafana draws the
live page. The first build takes longer.

> [!TIP]
> Do you have fewer than 8 CPUs? Start the lab without the live page:
> `docker compose -f deploy/compose.yaml up -d --build`

### Send a request

```sh
curl -i http://127.0.0.1:18080/light
curl -i http://127.0.0.1:18080/cpu
curl -i http://127.0.0.1:18080/io
```

You should see `200`. In the first few seconds you may see `503`. That means no worker is ready yet.

### Stop the lab

```sh
docker compose -f deploy/compose.yaml --profile monitoring down
```

This also deletes the numbers that Prometheus saved.

## Choose a routing method


| `-policy`      | Name                 | How it picks a worker                                           |
| -------------- | -------------------- | --------------------------------------------------------------- |
| `rr` (default) | Round Robin          | Each worker in turn.                                            |
| `wrr`          | Weighted Round Robin | In turn, but stronger workers get more.                         |
| `lr`           | Least Requests       | The one with the fewest open requests. This is the one to beat. |
| `lrt`          | Least Response Time  | The one with the fastest recent replies.                        |
| `p2c`          | Power of two choices | Looks at two workers and takes the less busy one.               |
| `halb`          | Hybrid Adaptive Load Balancer | Uses CPU, latency, active requests and error signals. The lab settings are early guesses; the measured ones are in `config/frozen/`. |


Change the method in the lab:

```sh
POLICY=lr make lab
```

You can also run the proxy outside Docker. Stop the Docker proxy first, because both use port 18080.

```sh
docker compose -f deploy/compose.yaml stop proxy
go run ./cmd/proxy -config config/proxy.json -policy lr
```

## Settings

Settings come from JSON files and command options.


| File                        | Used by                                              |
| --------------------------- | ---------------------------------------------------- |
| `config/proxy.json`         | The proxy when you run it outside Docker.            |
| `config/proxy.compose.json` | The proxy in the lab.                                |
| `config/worker.json`        | The workers. It sets reply sizes and amount of work. |


### Proxy options


| Option            | Lab variable     | Default                | What it does                                         |
| ----------------- | ---------------- | ---------------------- | ---------------------------------------------------- |
| `-config`         | none             | none, you must set it. | Names the settings file.                             |
| `-listen`         | none             | from the file.         | Sets the address to listen on.                       |
| `-policy`         | `POLICY`         | `rr`.                  | Sets the routing method.                             |
| `-seed`           | `SEED`           | `1`.                   | Sets the random start for `p2c`.                     |
| `-assignment-log` | `ASSIGNMENT_LOG` | `false`.               | Writes one line per request. `make lab` turns it on. |


### Time and size limits


| Limit                                                   | Lab value      |
| ------------------------------------------------------- | -------------- |
| Time to read the request headers.                       | 5 s.           |
| Time to read the whole request.                         | 10 s.          |
| Time to write the reply.                                | 30 s.          |
| Time a quiet client link stays open.                    | 60 s.          |
| Time to connect to a worker.                            | 1 s.           |
| Time to wait for a worker to start its reply.           | 10 s.          |
| Total time to wait on a worker (`forward_deadline_ms`). | 15 s.          |
| Spare links kept to each worker.                        | 100, for 30 s. |
| Largest request body.                                   | 1 MiB.         |


The proxy refuses a settings file unless both of these are true:

- The wait for a reply to start is shorter than the total wait.
- The read time plus the total wait is shorter than the write time.

### Other settings

- `weight` sets the strength of a worker for `wrr`. The default is 1.
- `lrt_ewma_alpha` sets how fast `lrt` forgets old reply times. The default is 0.2.
- `passive_health` turns on passive health. You must give all three values.

```json
"passive_health": {
  "consecutive_failures": <failures in a row before a worker is set aside>,
  "cooldown_ms": <wait before the test request, in milliseconds>,
  "max_ejected": <most workers that can be set aside at once>
}
```

These three have no default. Choose your own numbers when you try it.

### Replies from the proxy


| What happens                                           | Reply            |
| ------------------------------------------------------ | ---------------- |
| The path has no class.                                 | `404`.           |
| The request body is too large.                         | `413`.           |
| The request body cannot be read.                       | `400`.           |
| No worker is ready.                                    | `503`.           |
| The worker cannot be reached, or is too slow to start. | `502`.           |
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

`make lab` gives you these:


| Tool          | Address                                                          | Use it to                                     |
| ------------- | ---------------------------------------------------------------- | --------------------------------------------- |
| Grafana       | [http://127.0.0.1:13000](http://127.0.0.1:13000)                 | See the live page. You do not need to log in. |
| Prometheus    | [http://127.0.0.1:19090/targets](http://127.0.0.1:19090/targets) | Check that all four targets are up.           |
| Proxy numbers | [http://127.0.0.1:18080/metrics](http://127.0.0.1:18080/metrics) | See the raw values.                           |


The proxy gives these values:


| Name                             | Meaning                                           |
| -------------------------------- | ------------------------------------------------- |
| `proxy_requests_total`           | Counts requests by worker, class and reply code.  |
| `proxy_request_duration_seconds` | Measures the time spent on each request.          |
| `proxy_routing_decisions_total`  | Counts how often each worker was chosen.          |
| `proxy_backend_state`            | Shows `0` unhealthy, `1` recovering, `2` healthy. |


Read the record of requests:

```sh
# last 5 requests
docker compose -f deploy/compose.yaml logs --no-log-prefix --tail 5 proxy

# last 3 requests sent to worker2
docker compose -f deploy/compose.yaml logs --no-log-prefix proxy | grep '"backend":"worker2"' | tail -3

# each change in worker state
docker compose -f deploy/compose.yaml logs --no-log-prefix proxy | grep readiness
```

Times in the record are in UTC.

> [!WARNING]
> Grafana keeps its default admin password. The lab only listens on your own computer. Do not open
> these ports to a network.

## Test guides

Pick the guide that fits your question.


| Guide                                          | Question                                | You need        |
| ---------------------------------------------- | --------------------------------------- | --------------- |
| [1. Daily check](#1-daily-check)               | Is the code correct?                    | Go and Python.  |
| [2. Focused tests](#2-focused-tests)           | Does one part work?                     | Go.             |
| [3. Failure test](#3-failure-test)             | Is a stopped worker removed in time?    | Docker.         |
| [4. Live failure drill](#4-live-failure-drill) | Can I watch a failure happen?           | Docker, 8 CPUs. |
| [5. Fault by hand](#5-fault-by-hand)           | What if a worker says it is not ready?  | Docker.         |
| [6. Simple load](#6-simple-load)               | Can the lab take steady traffic?        | Docker and k6.  |
| [7. Measured run](#7-measured-run)             | How fast is it? Can I trust the number? | Docker, 8 CPUs. |
| [8. Weak worker run](#8-weak-worker-run)       | What if one worker is weaker?           | Docker, 8 CPUs. |


### 1. Daily check

```sh
make check
```

This checks the code style. It looks for common mistakes and runs the tests. It also checks that the
project documents agree with each other. It passes when it ends with no error.

### 2. Focused tests

Run all tests with the race detector. It finds places where two tasks use the same data in an unsafe
way.

```sh
go test -race ./...
```

Or test one part.

```sh
# routing methods
go test ./internal/router/... -run 'TestRoundRobin|TestSmoothWRR|TestLeastRequests|TestLRT|TestP2C'

# proxy rules and time limits
go test ./internal/router/... -run 'TestEmptyPool503|TestNoRetry|TestLimits|TestForwardDeadline'

# count of open requests
go test -race ./internal/router/... -run TestActiveWorkRelease

# health checks
go test ./internal/health/...

# passive health
go test -race ./internal/... -run 'TestPassiveState|TestPassiveEligibility|TestPassiveDisabled'
go test -race ./internal/router/... -run TestPassiveOutcome
go test -race -count=50 ./internal/... -run 'TestPassiveProbation|TestPassiveConcurrency'
go test -race -count=50 ./internal/... -run TestPassiveContract

# workers
go test ./cmd/worker/...

# proxy numbers and the live page file
go test ./internal/metrics/...

# run records and load run scripts
go test ./cmd/runrecord/... ./internal/runrecord/...
go test . -run 'TestPilot|TestCompose'
```

`-count=50` runs a test 50 times. One failure in 50 is still a failure.

### 3. Failure test

```sh
ASSIGNMENT_LOG=true make test-integration
```

The test sends 20 requests each second. Then it stops `worker2`. It passes if the proxy stops using
`worker2` within 5 seconds. You should see `--- PASS: TestStoppedWorkerExcluded`.

The lab keeps running after the test. Did it fail because too few requests were sent? Close heavy
apps and try again.

### 4. Live failure drill

1. Start the lab with `make lab`. Wait about 35 seconds.
2. Open [http://127.0.0.1:13000](http://127.0.0.1:13000).
3. In one terminal, send traffic. Press Ctrl-C to stop it.
   ```sh
    while true; do for p in light cpu io; do curl -s -o /dev/null http://127.0.0.1:18080/$p; sleep 0.05; done; done
   ```
4. In a second terminal, stop a worker. Watch for about 20 seconds.
   ```sh
    docker compose -f deploy/compose.yaml stop worker2
   ```
5. Start it again.
   ```sh
    docker compose -f deploy/compose.yaml start worker2
   ```

You should see this:


| When                           | What you see                                    |
| ------------------------------ | ----------------------------------------------- |
| Right after the stop.          | A few `502` errors.                             |
| About 5 seconds later.         | `worker2` turns red and gets no requests.       |
| A few seconds after the start. | `worker2` turns yellow and gets requests again. |
| 30 seconds after that.         | `worker2` turns green.                          |


Lines on the graphs slope for a few seconds. That is because each point is an average over a short
time.

### 5. Fault by hand

The worker keeps running, but it says it is not ready.

```sh
# set the fault, then wait for two health checks
docker kill -s USR1 cloudadapt-worker1-1
sleep 5

# shows 503
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18081/readyz

# remove the fault
docker kill -s USR2 cloudadapt-worker1-1
```

The word `kill` is only the Docker command to send a signal. The worker does not stop.

### 6. Simple load

This sends a steady flow of requests to `/light`. You need k6 on your computer.

```sh
k6 run -e RATE=20 -e DURATION=30s -e VUS=10 experiments/k6/light.js
```

`RATE` is the number of requests per second. `VUS` is how many senders k6 gets ready. Check that
`dropped_iterations` is zero before you read the times.

### 7. Measured run

A measured run starts a fresh lab and warms it up. Then it measures, saves the files and stops the
lab.

Do this first:

1. Stop the live page tools, because a run does not stop them.
   ```sh
    docker compose -f deploy/compose.yaml --profile monitoring down
   ```
2. Commit your changes to code, settings and scripts. If you do not, the run is invalid.
3. Give Docker 8 CPUs and 8 GiB of memory. Close heavy apps.

Then run it. Use a name you have never used.

```sh
RATE=200 DURATION=60s VUS=50 experiments/pilot.sh my-run-1
tail -1 results/runs.csv
```

You can also set `POLICY`, `SEED`, `SCENARIO` and `WARMUP` (30s to 60s).

Read `run_valid` first. A run is **invalid** if one of these happens:


| Cause                                      | Limit                            |
| ------------------------------------------ | -------------------------------- |
| The load tool used too much CPU.           | Over 80% of its CPUs, even once. |
| Requests were dropped.                     | More than 1%.                    |
| Too few requests worked.                   | Fewer than 10,000 after warm-up. |
| Code or settings were not committed.       | Any change.                      |
| You stopped the run, or files are missing. | Any case.                        |


The `invalid_reason` column says why. Raw files go to `results/raw/<name>/`. One row is added to
`results/runs.csv`. Do not edit these files. All the rules are in
[`experiments/README.md`](experiments/README.md).

### 8. Weak worker run

This makes `worker1` weaker than the others. The project uses method `a`, which gives it half a CPU.

```sh
WEAK=a MIX=e04 RATE=200 DURATION=60s VUS=50 experiments/pilot.sh my-weak-run-1
```

`MIX=e04` sends 70% light, 20% CPU and 10% I/O requests. See why we chose method `a` in
[ADR-10](docs/adr/ADR-10-weak-worker-emulation.md).

## Experiments

These tests are planned. None of them has final results yet. Their settings are fixed in
`config/frozen/` (see the [experiment guide](experiments/README.md#frozen-configurations)).


| ID       | Test                                              | Where              |
| -------- | ------------------------------------------------- | ------------------ |
| E01, E02 | Steady load, and load that goes up in steps.      | Local.             |
| E03      | A sudden jump in load.                            | Local.             |
| E04      | A mix of light, CPU and I/O requests.             | Local.             |
| E05      | One weaker worker. This is the main test of HALB. | Local.             |
| E06      | One slow worker.                                  | Local, then Azure. |
| E07      | One stopped worker.                               | Local, then Azure. |
| E08      | Self repair of a broken server.                   | Azure.             |
| E09      | Add and remove servers as load changes.           | Azure, later.      |
| E10      | Compare Azure's own load balancers.               | Azure, later.      |


> [!NOTE]
> The files in `results/` come from learning, checking and trial runs. They are not final results.

## Status and next steps


| Part                                    | State                      |
| --------------------------------------- | -------------------------- |
| Workers, proxy and health checks.       | Built.                     |
| Six routing methods.                    | Built.                     |
| Total time limit for each request.      | Built.                     |
| Passive health.                         | Built; off in the lab, on in the fixed test settings. |
| Load runs that check their own quality. | Built.                     |
| Live page and request record.           | Built.                     |
| HALB.                                   | Built and calibrated; no test results yet. |
| Fixed settings for the tests.           | Done, in `config/frozen/`. |
| Azure.                                  | Not built.                 |


Next steps:

1. Choose the load levels for the local tests (see the open questions in
   [current state](docs/agent/06_Current_State.md)).
2. Run the local tests.
3. Release version 0.1 with local results.
4. Test on Azure, then release version 0.2.

The full list is in the [product backlog](docs/agent/04_Product_Backlog.md).

## Known limits

- In the lab, a worker can pass its health check and fail requests. It still gets traffic.
- Without passive health, `lrt` can keep picking a worker that only fails.
- `lrt` does not try a slow worker again to see if it got faster. Do not use its results as final.
- With passive health on, a worker is not blamed for some uploads that cannot finish.
- Numbers on the live page help you watch. Final results come from load run records.
- The live page does not show passive health state or the times of faults.
- Nothing here has been tested on Azure.

## Your computer

The project was built and tested on a Mac with an Apple chip and Docker Desktop. We have not tested
other systems.

- The worker and proxy images can be built for both Intel and Arm chips.
- The fault signals and the measured run script need a Unix shell.
- Close heavy apps before you measure. A busy computer changes the results.

## Find your way around


| Folder or file       | What is inside                                        |
| -------------------- | ----------------------------------------------------- |
| `cmd/proxy`          | The proxy program.                                    |
| `cmd/worker`         | The worker program.                                   |
| `cmd/runrecord`      | The tool that writes the record of each load run.     |
| `internal/router`    | Routing methods, request handling and passive health. |
| `internal/health`    | Health checks.                                        |
| `internal/metrics`   | Proxy numbers and the request record.                 |
| `internal/runrecord` | Rules that decide if a run is valid.                  |
| `config`             | JSON settings. `config/frozen` is fixed for the tests. |
| `deploy`             | Docker files and Prometheus settings.                 |
| `experiments`        | Load scripts and tools to read results.               |
| `results`            | Run records and raw files.                            |
| `observability`      | Live page file, Grafana setup, pictures and proof.    |
| `docs/blueprint`     | The full design. Parts of it are not built yet.       |
| `docs/diagrams`      | Pictures of the system and their source files.        |
| `docs/adr`           | Notes on big design choices.                          |
| `docs/research`      | Background study and trial plans.                     |
| `docs/agent`         | Needs, task list and proof log.                       |
| `scripts`            | Checks for the project documents.                     |
| `.agents`, `.claude` | Helper skills and settings for AI tools.              |


Are you new to the code? Start at `cmd/proxy/main.go`. Then read `internal/router/proxy.go`.

## Fix common problems


| Problem                           | Fix                                                                         |
| --------------------------------- | --------------------------------------------------------------------------- |
| Docker shows an error about CPUs. | Give Docker 8 CPUs, or start without the live page.                         |
| A port is already in use.         | Free ports 18080 to 18083, 19090 and 13000.                                 |
| Every request gets `503`.         | Wait a few seconds. Then run `docker compose -f deploy/compose.yaml ps -a`. |
| The graphs are empty.             | Send traffic, and show a longer time range.                                 |
| A run name is refused.            | Each name works only once. Pick a new one.                                  |
| A run cannot get the pilot lock.  | Check that no run is active. Then remove `results/raw/.pilot-lock`.         |


## Not in this project

We will not add machine learning to routing, Kubernetes, a promise of uptime, real user data or
automatic retries.

## License

MIT. See [LICENSE](LICENSE).
