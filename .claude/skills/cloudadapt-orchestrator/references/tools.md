# Tools registry (by role)

Reference tools by role. If the preferred tool is missing, use the alternative.

| Role | Preferred | Alternative | Status |
|---|---|---|---|
| Code navigation | trail 0.30.5 CLI (`trail ask`, `trail skeleton`, `trail callers`; some hosts also expose trail MCP tools), just-me mode | `rg` + read | active |
| Go test standards | skill `golang-testing` (samber/cc-skills-golang) | Go docs `go.dev/doc` | active |
| Go concurrency standards | skill `golang-concurrency` (samber/cc-skills-golang) | `go test -race` + Go memory model | active |
| Load-test scripts | skill `k6` (grafana/skills), local runs only | k6 docs | active |
| Dashboards | skill `dashboarding` (grafana/skills) | Grafana docs | active |
| Compose | skill `docker-compose-patterns` (docker/skills) | Compose docs | active |
| Go language server | gopls MCP / Claude LSP tool | `go vet` | deferred by choice: not installed |
| Azure facts | microsoft-learn MCP | Microsoft docs web | Phase 2 only (Gate 1) |
| Multi-agent routing | Tetra orchestration (`tetra orch`, guide: `tetra skill show`) | Owner runs the agent by hand | active |
| Rust analysis & tooling | `cargo fmt`, `cargo clippy --all-targets -- -D warnings`, `cargo test --release` (`rust/`) | `make check` | active |

Installed project-local for Claude Code, Codex and Antigravity; versions pinned in `skills-lock.json`.
Review: when a phase starts, check each row is still used; remove what is not.
