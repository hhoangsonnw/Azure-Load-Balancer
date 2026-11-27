# 07 Evidence Log

Append-only. Add new entries at the bottom with the next EV number; never edit or delete an old
entry. If an entry turns out wrong, add a new one that corrects it and names the old ID.
**Type:** `decision` (owner said), `finding` (measured or read from a primary source),
`result` (test or experiment output), `default` (interpretation chosen by an agent, owner may override),
`conflict` (two sources disagree).

| ID | Date | Type | Related | Entry | Source / command |
|---|---|---|---|---|---|
| EV-01 | 2026-11-27 | finding | NFR-20 | P0 subscription check: allowed regions uaenorth, malaysiawest, japaneast, indonesiacentral, eastasia; only East Asia has usable sizes with quota (B2ats_v2, B2als_v2, D2s_v4); Total Regional vCPUs = 6; B2ats_v2 test VM created and deleted; Linux retail B2ats_v2 $0.0131/h, B2als_v2 $0.0526/h | `az vm list-usage`, `az vm list-skus --all`, `az policy assignment show --name sys.regionrestriction`, Azure Retail Prices API; blueprint ADR-09 |
| EV-02 | 2026-11-27 | finding | — | A user-created policy `cedar-allowed-regions` (East US / West Europe) blocked East Asia; owner deleted it and the cedar management groups. Only the system policy `sys.regionrestriction` remains | `az policy assignment delete`, `az account management-group delete` |
| EV-03 | 2026-11-27 | decision | OR-01, OQ-01 | Module path undecided; use placeholder `github.com/OWNER/cloudadapt` until the owner gives the real one | Owner interview |
| EV-04 | 2026-11-27 | decision | OR-02 | Dependencies: standard library + pre-approved `prometheus/client_golang`; others need approval | Owner interview |
| EV-05 | 2026-11-27 | decision | OR-03 | Git: agent commits on one branch per PB item; owner merges; never push to main | Owner interview |
| EV-06 | 2026-11-27 | decision | OR-04 | Azure: read-only commands allowed; any create/change/delete needs approval per run | Owner interview |
| EV-07 | 2026-11-27 | decision | OR-05 | All files, comments and commits in English | Owner interview |
| EV-08 | 2026-11-27 | decision | OR-06 | Done rule: tests + `go vet` + `gofmt` must pass | Owner interview |
| EV-09 | 2026-11-27 | decision | OR-07 | Repo public from the start | Owner interview |
| EV-10 | 2026-11-27 | decision | OR-08 | Go version: latest stable installed on the owner's Mac, pinned in go.mod | Owner interview |
| EV-11 | 2026-11-27 | decision | OR-09 | Config: JSON files + flags, no YAML | Owner interview |
| EV-12 | 2026-11-27 | decision | OR-10 | Licence: MIT | Owner interview |
| EV-13 | 2026-11-27 | decision | OR-11 | Commits: Conventional Commits with PB ID | Owner interview |
| EV-14 | 2026-11-27 | default | NFR-18, AC-05, PB-05 | Blueprint says "flip a private fault flag" and "no public fault-injection endpoints". Interpreted as: the fault flag is reachable only from loopback on the worker host. Owner may override | Blueprint §03, §05 |
| EV-15 | 2026-11-27 | decision | — | Agent pack v1 created from blueprint v3 and EV-03 to EV-13. Requirements docs exist to ground AI agents, not for a course | Owner, this session |
| EV-16 | 2026-11-28 | decision | OR-03, OR-12 | Multi-agent harness adopted (owner's direct request; tooling, so no PB). Claude = orchestrator, planner, risk reviewer, sole writer of docs/agent; Codex = execute, QA, fallback; Antigravity (Gemini 3.8 Flash only) = boilerplate. One PB at a time on its branch, sub-tasks in Orca child worktrees merged into it. Stages scaled by risk tier; PB-01, PB-03, PB-13, PB-18 owner-led. Trigger: verb + PB. Guards: ask only. Workers enable ponytail first and run `graft build` before done. Skills adopted: golang-testing, golang-concurrency, k6, dashboarding, docker-compose-patterns | Owner interview, harness-setup session |
| EV-17 | 2026-11-28 | default | EV-16 | Codex models per role, chosen by the agent from the owner's shortlist using `~/.codex/models_cache.json` descriptions: execute and fallback `gpt-6.2-sol` (medium/high/xhigh by tier); QA `gpt-6-luna` high; visual check `gpt-6.1-terra` low. Owner chose Sol over Terra for all coding. Owner may override | `~/.codex/models_cache.json`; owner interview |
| EV-18 | 2026-11-28 | result | PB-01, AC-01, NFR-06, OR-08 | Toolchain on owner's M1 (10 cores, 16 GiB): Go 1.27.4 darwin/arm64 (upgraded from 1.26.3; latest stable per go.dev = 1.27.4); Docker client 28.5.0 / server 29.1.3; Docker Compose v2.40.3-desktop.1; git 2.54.0; k6 v2.4.0. Docker Desktop resources fixed by owner at 8 CPUs / 8 GiB (VM reports 8 CPUs, 8,217,731,072 bytes). Note: Command Line Tools outdated (brew pkgconf reinstall failed); not needed for PB-01 | `go version`, `docker version`, `docker compose version`, `git --version`, `k6 version`, `docker info --format '{{.NCPU}} {{.MemTotal}}'`, `sysctl -n hw.ncpu hw.memsize`, `curl https://go.dev/VERSION?m=text` |
| EV-19 | 2026-11-28 | decision | OQ-01, OR-01, PB-02 | Go module path is `github.com/hhoangsonnw/Azure-Load-Balancer`, matching the GitHub remote; replaces the placeholder in OR-01 | Owner, this session |
