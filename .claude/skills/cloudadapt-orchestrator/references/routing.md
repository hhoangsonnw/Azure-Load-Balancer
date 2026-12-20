# Routing: tiers, roles, models

Workers are Antigravity (`agy`) only; Claude orchestrates and risk-reviews (owner, 2026-12-20, EV-259).
Model IDs come from `agy models` (read 2026-12-20). If one disappears, ask the owner and add an EV entry.

## Tiers
| Tier | Items | Why |
|---|---|---|
| learning | PB-01, PB-03, PB-13, PB-18 | The owner learns the tool: owner-led, no workers |
| risky | PB-08, PB-10, PB-20, PB-21, PB-22, PB-48, PB-49, PB-51, PB-52, PB-24, PB-57, PB-58 | State machine, active-work accounting, HALB scoring, fault evidence, latency measurement, stage 4 validation of all policies, calibration and freeze: subtle bugs pass simple tests |
| normal | every other Phase 1 item | |
Phase 2 items are `outline` and get tiered when refined. Azure changes always need the owner (OR-04).

## Stages
| # | Role | Who | Normal | Risky |
|---|---|---|---|---|
| 1 | Plan | Claude, main session | yes | yes, plus a risk list |
| 2 | Execute (all writing, boilerplate included) | antigravity · `gemini-pro-orchestrator-neon` | yes | yes |
| 3 | QA verify | antigravity · `gemini-4-carbon-high` | yes | yes |
| 3b | Adversarial tests | antigravity · `gemini-4-carbon-high` | skipped | yes |
| 4 | Risk review | Claude `pb-reviewer` subagent | `sonnet`, effort medium | session model, effort high |
| F | Fallback | antigravity · `gemini-pro-orchestrator-neon` | yes | yes |

The Assist stage is gone: it named Gemini 3.8 Flash, which `agy models` no longer lists.

## Starting a worker
`--agent antigravity` fails (Tetra does not find `agy` on its PATH), so start by command; `--model`
goes inside it:
```text
tetra orch worker-start --run <run_id> --task <task_id> --lease-ms 0 \
  --command "$HOME/.local/bin/agy --model <model> --dangerously-skip-permissions" ...
```
The start gives the worker no task text. In a new worktree first accept the folder-trust prompt
(`tetra terminal send <pane> --keys enter`), then send
`tetra terminal send <pane> --text "read <spec file> and carry it out" --enter`.
After every start, read the pane (`tetra orch worker-read --dispatch <id>`), record the model it
shows in the EV entry, and stop the worker if it is not the one in the table.

Never give a Gemini worker licence or other verbatim standard texts: its content filter blocks them
as "copyrighted" (EV-21). Fetch those deterministically (e.g. `api.github.com/licenses/mit`) instead.
