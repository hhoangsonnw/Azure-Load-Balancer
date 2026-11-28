# CloudAdapt: rules for Codex, Antigravity and other agents

CloudAdapt is a Go L7 load-balancing testbed (proxy + six policies + three workers).
You normally work as an Orca worker: your task spec is authoritative and self-contained. Do not
read `docs/agent/` unless the spec names it as an input; the rules below always apply.

## First step of every task
Turn on ponytail: `/ponytail full` if your agent has it. Otherwise follow the five ponytail rules
in your task spec (need, reuse, stdlib, shortest diff, one test per non-trivial branch).

## Rules
- Do only the task in your spec, inside the files it lists under Ownership.
- Dependencies: Go standard library + `github.com/prometheus/client_golang`. Anything else: ask.
- English only. Conventional Commits with the PB ID: `feat(router): add round robin [PB-09]`, with the AC and NFR IDs in the body.
- Never push, never touch `main`. Never read or commit secrets, `.env*`, `*.tfvars` or Terraform state.
- Do not edit `docs/agent/`, `CLAUDE.md` or `AGENTS.md`: the orchestrator owns them.
- No Azure changes (`terraform apply/destroy`, `az … create/delete/update`). Read-only `az … list/show` only.
- No `k6 cloud`: all load tests run locally.
- Never invent a number, port or threshold: if your spec lacks one, ask through Orca.

## Before you report done
1. `gofmt -l .` prints nothing; `go vet ./...` and `go test ./...` pass (after PB-02: `make check`).
2. `trail build` (refreshes the code graph).
3. Send `worker_done` with the command outputs in the summary.

## Tools
- `trail ask "<question>"`, `trail skeleton <file>`, `trail callers <symbol>` before reading files.
- Skills in `.agents/skills/`: golang-testing, golang-concurrency, k6, dashboarding, docker-compose-patterns.
