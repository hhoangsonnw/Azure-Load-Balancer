# CloudAdapt: instructions for Claude Code

CloudAdapt is a Go L7 load-balancing **testbed** (not a business app) with Rust analysis and tooling
in `rust/` (no Python): one reverse proxy, six policies (RR, smooth weighted RR, Least Requests,
Least Response Time, P2C, HALB), three workers locally in Docker, later three Azure VMs. Solo student
project, ~7–8 h/week.

## Read order
1. This file, plus the two imported below (owner rules and current state).
2. The backlog item you are working on: `docs/agent/04_Product_Backlog.md`.
3. Its acceptance criteria (`03_Acceptance_Criteria.md`) and the NFRs they cite (`02_NFR.md`).
4. Only the blueprint sections those items cite: `docs/blueprint/CloudAdapt_Technical_Blueprint_v3.md`.
Other files (`01_Epics`, `05_Traceability`, `07_Evidence_Log`, `08_Target_and_Non_Goals`) on demand.
Decided questions and how things work are not auto-loaded: `grep` `docs/agent/10_Answered_Questions.md`
and `11_System_Notes.md` (by ID, package or file) before planning, reviewing, choosing a value or
asking a new OQ.

@docs/agent/09_Owner_Rules.md
@docs/agent/06_Current_State.md

## Source-of-truth ranking (higher wins on conflict)
1. The owner's explicit instruction in the current session
2. `09_Owner_Rules.md`
3. Blueprint v3 (design and numbers)
4. `02_NFR.md` → 5. `03_Acceptance_Criteria.md` → 6. `04_Product_Backlog.md` → 7. everything else

If two sources disagree, **stop**: do not pick one silently. Add an OQ to `06_Current_State.md`,
an EV entry describing the conflict, and ask the owner.

## Hard rules
- **Cite IDs.** Every plan, commit and PR names the PB item and the AC/NFR IDs it satisfies.
- **Never invent** a number, threshold, port, command result, Azure fact or requirement. If a
  value is missing, use the default named in the files; if none exists, add an OQ and ask.
- **Stay in scope.** Work only on the current PB item. A change that traces to no PB/AC/NFR is not
  made; propose it as a new PB item instead. Never build anything in `08_Target_and_Non_Goals.md` → Non-goals.
- **Evidence over memory.** Claims about behaviour ("works", "P95 improved") need a command output
  or test result recorded in `07_Evidence_Log.md`. Experiment results are never edited after the fact.
- **IDs are stable.** Never renumber or delete an ID; mark retired items `retired` with a reason.
- **No secrets.** Never read, print or commit credentials, `.env`, `*.tfvars` values or Terraform state.
- `.claude/settings.json` asks before Azure changes, `go get` and reading secrets; it is a backstop,
  not permission to try. Push and merge have no prompt and still need the owner's instruction (OR-03).

## Session protocol
**Start:** read Current State → pick the item it names as next ready (or the one the owner names;
its `depends on` items must be `done`) → set it to `doing` → state a short plan citing IDs.

**Work:** branch `pb-NN-short-name`; small commits, Conventional Commits with the PB ID, e.g.
`feat(router): add round robin [PB-09]`, with the AC and NFR IDs in the body
(`AC-10, NFR-11`). Tests come with the code, never later.

**Done (all required; documents-only items need only the trace check and a review for items 1, OR-06):**
1. `gofmt -l .` prints nothing; `go vet ./...` and `go test ./...` pass; after PB-02: `make check`
   covers Go (`gofmt`, `go vet`, `go test`) and Rust (`cargo fmt --check`, `cargo clippy --all-targets -- -D warnings`, `cargo test --release`, `make trace`).
2. Every AC of the item is verified by the method it names.
3. Append an EV entry: date, PB, ACs verified, command(s) run, short result.
4. Backlog: status `done`, actual hours. Traceability: add the EV to the PB's rows. Current State: next
   ready item, new OQs. What now exists and its limits go to `11_System_Notes.md`; answered OQs to `10`.
5. Run `make trace` (`rust/target/release/check-trace`); it must print `OK`.
6. Ask the owner to review and merge. Never merge into `main` or push without the owner's instruction.

**Blocked:** set status `blocked`, record why (EV + OQ), stop and ask.

## Sessions and compaction
- One session per backlog item or unrelated task: when it ends, `/handoff:save`, `/clear`, `/handoff:pickup`.
- A wait under 1 hour (worker, script): stay in the session. A longer wait (campaign, overnight):
  `/handoff:save` first and return in a fresh session. Exception: mid-debugging with unwritten reasoning.

## Compact instructions
Keep: PB, AC and NFR IDs; branch; accepted decisions; must-be-proven list; known defects; verification
commands with their results; open OQs; running processes and anything that forbids commits. Drop raw
logs, file dumps and diffs that can be re-read.

## Harness (multi-agent)
**Goal:** run each PB through role stages (plan → execute → QA → risk review, fallback), routed by
Tetra orchestration (`tetra orch`) to Claude and Antigravity, with a set model per role (EV-16, EV-253, EV-259).

**Entry point (hard gate):** a request to *do* a PB item ("do / start / implement / continue PB-NN",
"do next") → invoke the `cloudadapt-orchestrator` skill before anything else. Everything else
(questions, explanations, status or git checks, small direct edits) → answer directly, no `tetra orch`.

- Routing, tiers and models: `.claude/skills/cloudadapt-orchestrator/references/routing.md`.
- Learning items (PB-01, PB-03, PB-13, PB-18) are owner-led: no workers.
- Worker rules: `AGENTS.md`. Risk reviewer: `.claude/agents/pb-reviewer.md`.

| Date | Change | Target | Reason |
|---|---|---|---|
| 2026-11-28 | Harness created | orchestrator skill, pb-reviewer, AGENTS.md, 5 skills, settings | Owner request, interview 2026-11-27/28 (EV-16) |
| 2026-11-28 | No licence/standard texts to Antigravity | routing.md | Gemini filter blocked MIT text in PB-02 (EV-21) |
| 2026-11-28 | graft 0.21.1 → trail 0.30.5 (just-me) | orchestrator, task-spec, tools, pb-reviewer, AGENTS.md, settings | Owner request after audit (EV-23) |
| 2026-11-28 | Normal-tier review on Sonnet; filter Orca JSON | orchestrator SKILL.md, routing.md | /doctor: orchestrator was 10% of usage; owner approved |
| 2026-11-28 | Learning items need no reviewer; FIX/BLOCK routes; Assist commits; worker restrictions in the spec header; push prompt text | orchestrator, routing, task-spec, tools, pb-reviewer, AGENTS.md | P1.1 audit, owner approved (EV-43, EV-44) |
| 2026-12-01 | Project skills in `.claude/skills` are links to `.agents/skills` (one copy) | `.claude/skills` | Owner-approved repository cleanup (EV-101) |
| 2026-12-01 | PB-48 runs in the risky tier | routing.md | State machine and concurrency; owner picked (EV-103) |
| 2026-12-03 | Normal-tier writer `gpt-6.2-sol` medium → `gpt-6-luna` high; PB-55 is the trial | routing.md, orchestrator | Replay results; owner approved (EV-135) |
| 2026-12-03 | PB-49 and PB-51 run in the risky tier | routing.md | A subtle bug there would affect results; owner picked (EV-138) |
| 2026-12-07 | PB-52 runs in the risky tier | routing.md | Stage 4 result decides the freeze entering PB-24; owner picked (EV-178) |
| 2026-12-03 | The planner writes no code or tests and QA reruns after any such change; the long wait runs in the background; child worktrees name their base branch | orchestrator SKILL.md | Harness review and PB-55; owner approved (EV-139) |
| 2026-12-07 | PB-24 runs in the risky tier | routing.md | The freeze fixes the settings every evaluation run uses; owner picked (EV-185) |
| 2026-12-08 | PB-57 runs in the risky tier | routing.md | Lab lock and a local control surface; owner picked (EV-203) |
| 2026-12-08 | PB-58 runs in the risky tier | routing.md | It adds code beside the measured router; owner picked (EV-222) |
| 2026-12-05 | Current State split into `06`, `10`, `11`; auto-compact window 300000; session and compaction rules; planner and reviewer grep `10` and `11` | docs/agent, check_trace.py, CLAUDE.md, orchestrator, pb-reviewer, settings | Owner requested context audit (EV-159) |
| 2026-12-17 | Migrated all Python tooling to Rust (`rust/`); retired Python universally across repo, harness, and rules | rust/, Makefile, README.md, CLAUDE.md, AGENTS.md, .claude/, docs/agent/, experiments/, internal/runrecord/ | Owner instruction: universal Rust tooling (EV-245) |
| 2026-12-19 | Orca orchestration → Terux (`terux orch`): commands, worktree flags, reporting lines in the worker spec; model and effort no longer settable per worker (OQ-133); trail section kept out of AGENTS.md | orchestrator SKILL.md, routing.md, task-spec.md, tools.md, AGENTS.md, CLAUDE.md | Owner instruction; Codex worker test 2026-12-18 (EV-253) |
| 2026-12-19 | Terux renamed to Tetra: CLI `tetra orch`; `TERAX_*` variables and `terax/` branch prefix unchanged | orchestrator SKILL.md, routing.md, task-spec.md, tools.md, AGENTS.md, CLAUDE.md | Owner said so; `tetra --version` 0.9.0 (EV-254) |
| 2026-12-20 | Codex and the Assist stage removed: Antigravity `gemini-pro-orchestrator-neon` writes and falls back, `gemini-4-carbon-high` runs QA and adversarial tests; Claude still orchestrates and risk-reviews | routing.md, orchestrator SKILL.md, task-spec.md, CLAUDE.md | Owner instruction (EV-259) |

## Commands
`make check` (fmt, vet, test, trace check) · `go test ./...` · `cargo test --release --manifest-path rust/Cargo.toml` · `make trace` (`rust/target/release/check-trace`) ·
local lab: `docker compose -f deploy/compose.yaml up -d --build`, or with Prometheus and Grafana
`make lab` (8 Docker CPUs) · `make test-integration` (needs Docker). Azure: read-only `az … list/show`,
`terraform validate` and `terraform plan` only.
