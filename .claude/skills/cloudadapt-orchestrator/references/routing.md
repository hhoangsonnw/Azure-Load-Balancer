# Routing: tiers, roles, models

Models come from Codex's model list (`~/.codex/models_cache.json`, read 2026-11-28, EV-17).
If a model disappears, use the next one in that list's priority order and add an EV entry.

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
| 2 | Execute | codex | `gpt-6-luna`, `--effort high` | `gpt-6.2-sol`, `--effort high` |
| 2b | Assist (parallel with 2) | antigravity · no `--model` (inherits Gemini 3.8 Flash) | boilerplate only | boilerplate only |
| 3 | QA verify | codex · `gpt-6-luna` | `--effort high` | `--effort high` |
| 3b | Adversarial tests | codex · `gpt-6.2-sol` | skipped | `--effort xhigh` |
| 4 | Risk review | Claude `pb-reviewer` subagent | `sonnet`, effort medium | session model, effort high |
| F | Fallback | codex · `gpt-6.2-sol` | `--effort xhigh` | `--effort xhigh` |

## Model and effort (Tetra)
`tetra orch worker-start` has no `--model` or `--effort` flag. `--agent codex` launches
`codex --no-daemon --dangerously-bypass-approvals-and-sandbox` with the model Codex itself picks.
The Normal/Risky columns above are therefore the **intended** values, not enforced ones (OQ-133).
After every `worker-start`, read the pane (`tetra orch worker-read --dispatch <id>`), record the model
and effort it shows in the EV entry, and flag any difference from the table. In the 2026-12-18 test the
default `gpt-6.1-terra` was refused on the owner's ChatGPT account and Codex switched itself to
`gpt-6-luna low` (EV-253). Agent names: `codex`, `antigravity` (`agy`), `claude`.

Assist gets only bounded files (Dockerfile, Compose, k6 scripts, README). Never Go logic:
Gemini Flash is fast but weaker at multi-step reasoning. Never licence or other verbatim
standard texts: Gemini's content filter blocks them as "copyrighted" (EV-21). Fetch those
deterministically (e.g. `api.github.com/licenses/mit`) instead.

Antigravity's launch receipt reports no model: read its terminal footer, record the model, and stop
the worker if it is not Gemini 3.8 Flash (EV-16).

## Why these models
- `gpt-6.2-sol`: listed as "fast, go-to model for coding". Writes risky items; attacks and fallback.
- `gpt-6-luna`: "fast and affordable for easier tasks". QA verify is mechanical and needs thoroughness, so effort is high.
  Also writes normal items since 2026-12-03: in replays of PB-19 and PB-21 it matched Sol on hidden
  tests for about a fifth of the plan limit (EV-135). PB-55 is its first live item; if it does worse
  there, the owner decides whether to go back. Fix rounds stay with the writer; fallback stays Sol.
