---
name: cloudadapt-orchestrator
description: >-
  Entry point for CloudAdapt work. Invoke before acting on any request to DO a backlog item:
  "do PB-NN", "start PB-NN", "implement PB-NN", "continue PB-NN", "do next", "next item",
  "re-run / redo / fix PB-NN", "resume the PB", "finish PB-NN". Runs the PB through role stages
  (plan → execute → QA → risk review, fallback on failure) and routes each stage to Claude, Codex
  or Antigravity through Orca orchestration, with a set model and effort per role. Do NOT invoke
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
1. Not a request to do a PB item → answer directly, stop. No Orca calls.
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

## Phases 3–5: run the stages through Orca
Load the Orca guide once per session: `orca skills get orchestration`. Then:
```text
orca orchestration run-create --objective "PB-NN: <item>" --json
# Execute (+ Assist in parallel), each in a child worktree off the PB branch:
orca orchestration worker-start --spec "<spec>" --worktree new-child --name pb-NN-exec \
  --base-branch pb-NN-short-name --agent codex --model <gpt-6-luna normal | gpt-6.2-sol risky> --effort high --json
orca orchestration worker-start --spec "<spec>" --worktree new-child --name pb-NN-assist \
  --base-branch pb-NN-short-name --agent antigravity --json
# Run this wait as a background command (see below):
orca orchestration check --wait --types "worker_done,escalation,question" --timeout-ms 900000 --json
```
Run `check --wait` with the Bash tool's `run_in_background`: 900000 ms is longer than the 600000 ms
a foreground command may run. You are notified when it ends.

Right after each child `worker-start`, confirm the new worktree holds the PB branch:
`git -C <worktree> merge-base --is-ancestor pb-NN-short-name HEAD`. Without `--base-branch`, Orca
based a child worktree on `main` (EV-137). If the check fails, fast-forward the child before the
worker commits, or stop the worker.
For every message: answer questions with `reply`, validate each `worker_done` against the expected
Dispatch, then `worker-release` it before `check --ack`. Check `launch.effective` matches what you
requested; record any mismatch, and write "model not reported" when the receipt shows none.

After each accepted sub-task: check the child branch holds the reported commit, merge it into the
PB branch (`git merge --no-ff`), run `trail build`, and read the merged diff.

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
- An unknown worker state is not a failure: follow the Orca guide's recovery reference.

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
Read the PB branch log and `orca orchestration worker-list --json` for the bound Run. Skip stages
whose output is merged and accepted; restart from the first missing one with a fresh Dispatch.

## Token rules
- Read docs by ID with `grep`, not whole files. Use trail (`trail ask`, `trail skeleton`) for code.
- Specs carry exactly what a worker needs; never paste the blueprint.
- Review diffs, not trees; the reviewer reads full files only on the risky tier.
- Never print raw Orca JSON. Pipe every `orca … --json` through a short `jq` filter that keeps
  only the fields you act on (ids, state, `launch`, message type/subject/body, outcome). `check
  --wait` streams keepalive lines first: keep only the final JSON object (`sed -n '/^{$/,$p'`).

## Test scenarios
- "what is HALB?" → direct answer, no Orca calls.
- "do PB-01" → owner-led path, no worker-start.
- "do PB-04" (normal) → plan, Execute (Luna high), QA (Luna high), review (Sonnet, medium).
- "do PB-10" (risky) → adds Sol high execute, adversarial (Sol xhigh), review (high).
- Execute fails twice → fallback (Sol xhigh), then blocked + ask owner.
