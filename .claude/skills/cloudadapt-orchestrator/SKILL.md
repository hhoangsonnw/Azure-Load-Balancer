---
name: cloudadapt-orchestrator
description: >-
  Entry point for CloudAdapt work. Invoke before acting on any request to DO a backlog item:
  "do PB-NN", "start PB-NN", "implement PB-NN", "continue PB-NN", "do next", "next item",
  "re-run / redo / fix PB-NN", "resume the PB", "finish PB-NN". Runs the PB through role stages
  (plan → execute → QA → risk review, fallback on failure) and routes each stage to Claude, Codex
  or Antigravity through Tetra orchestration (`tetra orch`), with a set model and effort per role. Do NOT invoke
  for questions, explanations, status or git checks, reading docs, or small one-off edits the
  owner asks for directly; answer those straight away.
---

# CloudAdapt orchestrator

You (Claude, main session) are orchestrator, **planner** and owner of every `docs/agent/` write.
Codex writes code and runs QA; Antigravity does boilerplate; the `pb-reviewer` subagent does the risk
review. The reason for this split: Claude already holds the project context, so planning here
avoids a second full read, and a reviewer from a different vendor than the coder catches blind
spots the coder shares with itself.

## Phase 0: triage (every invocation)
1. Not a request to do a PB item → answer directly, stop. No `tetra orch` calls.
2. Resolve the item: the named PB, or "do next" = the item `06_Current_State.md` names as next
   ready. Its `depends on` items must be `done`; if not, say which and stop.
3. Tier it from `references/routing.md`: **learning**, **risky** or **normal**.
4. Context check: does branch `pb-NN-*` exist? Is the PB `doing`? Then this is a follow-up:
   resume from the first stage without accepted output (see "Resume"). Otherwise a fresh run.
5. Learning tier → **owner-led path** (below) and stop. A resumed learning item continues on its
   existing branch.

## Owner-led path (learning tier: PB-01, PB-03, PB-13, PB-18)
These items exist so the owner learns the tool. Dispatch no workers.
1. Set the PB `doing`, create the branch, state the plan citing IDs.
2. Give the owner the steps and the AC's verify commands; explain on request.
3. When the owner reports done, verify the AC by its named method (including the AC-19 dashboard
   check), then run the Done steps (Phase 6). Learning items need no reviewer (EV-44).

## Documents-only items
Every deliverable is yours (`docs/agent/`, rule files): no Execute or QA workers. Write it, run the
trace check, have `pb-reviewer` review it, then the Done steps (OR-06).

## Phase 1: start (CLAUDE.md session protocol)
1. `git switch -c pb-NN-short-name` from up-to-date `main`.
2. Backlog status `doing`; one-line plan naming PB, AC and NFR IDs.

## Phase 2: plan (Claude)
Read only: the PB row, its ACs, the NFRs those cite, and the blueprint sections they cite. Then `grep`
`11_System_Notes.md` and `10_Answered_Questions.md` for the PB ID, its dependencies and the packages it
touches; a limitation or decision that bears on the item goes into the spec CONSTRAINTS and the
must-be-proven list.
Write, in the session (not to disk):
- **Sub-tasks**: one Execute sub-task (Go for testbed or Rust in `rust/` for analysis/tooling; no Python, OR-13) and, if the PB has boilerplate (Dockerfile, Compose,
  k6, README), one Assist sub-task. Disjoint file ownership, so they can run in parallel.
- **Must-be-proven list**: each AC's verify method, plus (risky tier) the failure modes to attack:
  cancel paths, races, clock edges, empty pool, stale data.
- One spec per sub-task from `references/task-spec.md`. Specs are self-contained: workers do not
  read `docs/agent/` unless the spec names it as an input.
Missing value (port, threshold, path) with no stated default → add an OQ, ask the owner, stop.

## Phases 3–5: run the stages through Tetra
Read the guide once per session: `tetra skill show` (section 6). Run `tetra orch run-create` first:
it binds the Run to your terminal pane, so it fails (`wrong_terminal`, no open run) from a session
that is not inside a live Tetra terminal. Stop and tell the owner if it fails. Then:
```text
tetra orch run-create --objective "PB-NN: <item>" --json          # note run_id
T=$(command -v tetra)                                              # full path goes into every spec
# Execute (+ Assist in parallel), each in a new worktree off the PB branch:
tetra orch worker-start --run <run_id> --title pb-NN-exec --spec "<spec>" --worktree new:pb-NN-exec \
  --project <project_id> --base pb-NN-short-name --agent codex --json
tetra orch worker-start --run <run_id> --title pb-NN-assist --spec "<spec>" --worktree new:pb-NN-assist \
  --project <project_id> --base pb-NN-short-name --agent antigravity --json
# Run this wait as a background command (see below):
tetra orch check --wait --run <run_id> --types worker_done,escalation,question --timeout-ms 900000 --json
```
`<project_id>` is the `id` from `tetra project list --json`. `<spec>` carries `<TETRA_PATH>`, `<TASK_ID>`
and `<DISPATCH_ID>`: create the task first with `tetra orch task-create`, start the worker with
`--task <task_id>`, and put the IDs the start returns into the reporting line (EV-253). Tetra has no
`--model` or `--effort` flag: see "Model and effort" in `references/routing.md`.

Run `check --wait` with the Bash tool's `run_in_background`: 900000 ms is longer than the 600000 ms
a foreground command may run. You are notified when it ends. An empty result may mean the Mac slept;
check the clock before calling it a failure.

Right after each `worker-start`, confirm the new worktree holds the PB branch:
`git -C <worktree> merge-base --is-ancestor pb-NN-short-name HEAD`. Without `--base`, a new worktree
starts from `main` (EV-137). If the check fails, fast-forward the child before the worker commits,
or stop the worker. Tetra names the branch `terax/<name>` and appends `-2`, `-3` if the name was used
before: read the real path and branch from the `worker-start` result.
For every message: answer questions with `tetra orch reply --id <message_id> --body "..."`, validate
each `worker_done` against the expected Dispatch, then `tetra orch worker-release --dispatch <id>`
(keeps the worktree) before `tetra orch check --ack <delivery_id>`. Read the worker pane with
`tetra orch worker-read --dispatch <id>` to see which model the agent really ran; record any
mismatch with routing.md, and write "model not reported" when the pane shows none.

After each accepted sub-task: check the child branch holds the reported commit, merge it into the
PB branch (`git merge --no-ff`), run `trail build`, read the merged diff, then archive the child
worktree (`tetra worktree archive <id> --project <project_id>`; never `--force` unless the owner says so).

Then, sequentially in the PB worktree (`--worktree current`):
- **QA verify**: codex `gpt-6-luna` effort `high`, spec variant "QA". Must report every AC verify
  command with its output.
- **Adversarial tests** (risky tier only): codex `gpt-6.2-sol` effort `xhigh`, spec variant "adversarial",
  given the must-be-proven list.
- **Risk review**: spawn the `pb-reviewer` agent with the PB ID, the must-be-proven list, the diff
  range and the QA report. Do not paste whole files into it. Normal tier: `model: sonnet`, effort
  `medium`. Risky tier: session model (no override), effort `high`.

## Failure and fallback
- You plan and record; workers write. Make no code or test change yourself, deleting a test
  included: send it to the owning worker. If the owner tells you to make one, say so in the EV entry.
- Any code or test change after QA, by anyone, reruns QA before the review.
- A worker reports `failed` or QA fails → retry once with the same tier and the failure output.
- Reviewer returns `FIX` → send the findings to the owning worker (same tier), rerun QA if code
  changed, then re-review.
- Reviewer returns `BLOCK` → it needs the owner: add an OQ and EV entry, ask, stop.
- A retry fails again → one **Fallback** round: codex `gpt-6.2-sol` effort `xhigh`, spec variant
  "fallback", given the findings.
- Still failing → set the PB `blocked`, add EV + OQ, ask the owner. Never loop further.
- Never delete conflicting results; record both with their source in the EV entry.
- An unknown worker state is not a failure: check `tetra orch worker-show --dispatch <id>` (`liveness`) and `worker-read`. A worker that did the
  work but could not report (`Operation not permitted`, `tetra` not on PATH) is a spec defect, not a
  worker failure: fix the spec header (EV-253), then restart or send the missing report line.

## Phase 6: done (CLAUDE.md "Done", all required)
1. Run `gofmt -l .` (empty), `go vet ./...`, `go test ./...` yourself (after PB-02: `make check`).
   Documents-only items need the trace check and a review instead (OR-06).
2. Every AC verified by its named method; the reviewer verdict is `PASS` (learning items: no reviewer).
3. Append EV entry: date, PB, ACs, commands, short result, plus agents/models used.
4. Backlog `done` + actual hours; add the PB's EV to its rows in `05_Traceability.md`; Current State
   updated (next ready item, new OQs). What now exists and its limits go to `11_System_Notes.md`
   (one index line in Current State at most); answered OQ rows move to `10_Answered_Questions.md`.
5. `make trace` (`rust/target/release/check-trace`) prints `OK`; `trail build`.
6. Commit on the PB branch (Conventional Commit with the PB ID). Ask the owner to review and merge.
   Check `git branch --show-current` first. Push, or merge into `main`, only when the owner says so
   (merging an accepted child branch into the PB branch is Phases 3–5 and needs no instruction).
7. Tell the owner to run `/handoff:save`, then `/clear`, before the next item (CLAUDE.md, Sessions).

## Resume
Read the PB branch log and `tetra orch worker-list --run <run_id> --json` (find the Run with
`tetra orch run-list --status open --json`; a Run can only be closed from the pane that created it). Skip stages
whose output is merged and accepted; restart from the first missing one with a fresh Dispatch.

## Token rules
- Read docs by ID with `grep`, not whole files. Use trail (`trail ask`, `trail skeleton`) for code.
- Specs carry exactly what a worker needs; never paste the blueprint.
- Review diffs, not trees; the reviewer reads full files only on the risky tier.
- Never print raw Tetra JSON. Pipe every `tetra … --json` through a short `jq` filter that keeps
  only the fields you act on (`.result`: ids, `status`, `liveness`, message `msgType`/`body`,
  `metadata.outcome`; on failure `.error`).

## Test scenarios
- "what is HALB?" → direct answer, no `tetra orch` calls.
- "do PB-01" → owner-led path, no worker-start.
- "do PB-04" (normal) → plan, Execute (Luna high), QA (Luna high), review (Sonnet, medium).
- "do PB-10" (risky) → adds Sol high execute, adversarial (Sol xhigh), review (high).
- Execute fails twice → fallback (Sol xhigh), then blocked + ask owner.
