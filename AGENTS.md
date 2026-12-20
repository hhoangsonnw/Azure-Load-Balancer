# CloudAdapt: rules for Codex, Antigravity and other agents

CloudAdapt is a Go L7 load-balancing testbed (proxy + six policies + three workers) with Rust analysis and tooling in `rust/` (no Python).
You normally work as a Tetra orchestration worker (`tetra orch`): your task spec is authoritative and
self-contained. Do not read `docs/agent/` unless the spec names it as an input; the rules below always apply.

## First step of every task
Turn on ponytail: `/ponytail full` if your agent has it. Otherwise follow the five ponytail rules
in your task spec (need, reuse, stdlib, shortest diff, one test per non-trivial branch).

## Rules
- Do only the task in your spec, inside the files it lists under Ownership.
- Dependencies: Go standard library + `github.com/prometheus/client_golang`; Rust tooling in `rust/` (`Cargo.toml` / `Cargo.lock`, no Python, OR-13). Any new Go module or Rust crate: ask.
- English only. Conventional Commits with the PB ID: `feat(router): add round robin [PB-09]`, with the AC and NFR IDs in the body.
- Never push, never touch `main`. Never read or commit secrets, `.env*`, `*.tfvars` or Terraform state.
- Do not edit `docs/agent/`, `CLAUDE.md` or `AGENTS.md`: the orchestrator owns them.
- No Azure changes (`terraform apply/destroy`, `az … create/delete/update`). Read-only `az … list/show` only.
- No `k6 cloud`: all load tests run locally.
- Never invent a number, port or threshold: if your spec lacks one, ask with `tetra orch ask --body "<question>" --json`.

## Before you report done
1. `make check` passes (`gofmt -l .` prints nothing, `cargo fmt --check`, `go vet ./...`, `cargo clippy --all-targets -- -D warnings`, `go test ./...`, `cargo test --release`, and `make trace`).
2. `trail build` (refreshes the code graph).
3. Run `tetra orch check --json` for late coordinator messages, then report once with
   `tetra orch worker-done --task <task_id> --dispatch <dispatch_id> --outcome succeeded|failed --summary "<outputs>" --json`.

## If `tetra` fails
- `runtime_access_denied` / `Operation not permitted`: your sandbox blocked the local socket. Re-run
  that `tetra` command with escalated permissions (Codex: `sandbox_permissions: ["require_escalated"]`).
  Do not treat Tetra as down (EV-253).
- `tetra: command not found`: call it by the full path your spec names.

## Tools
- `trail ask "<question>"`, `trail skeleton <file>`, `trail callers <symbol>` before reading files.
- Skills in `.agents/skills/`: golang-testing, golang-concurrency, k6, dashboarding, docker-compose-patterns.
