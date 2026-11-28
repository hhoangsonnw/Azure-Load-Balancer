# Routing: tiers, roles, models

Models come from Codex's model list (`~/.codex/models_cache.json`, read 2026-11-28, EV-17).
If a model disappears, use the next one in that list's priority order and add an EV entry.

## Tiers
| Tier | Items | Why |
|---|---|---|
| learning | PB-01, PB-03, PB-13, PB-18 | The owner learns the tool: owner-led, no workers |
| risky | PB-08, PB-10, PB-20, PB-21, PB-22 | State machine, active-work accounting, HALB scoring: subtle bugs pass simple tests |
| normal | every other Phase 1 item | |
Phase 2 items are `outline` and get tiered when refined. Azure changes always need the owner (OR-04).

## Stages
| # | Role | Who | Normal | Risky |
|---|---|---|---|---|
| 1 | Plan | Claude, main session | yes | yes, plus a risk list |
| 2 | Execute | codex · `gpt-6.2-sol` | `--effort medium` | `--effort high` |
| 2b | Assist (parallel with 2) | antigravity · no `--model` (inherits Gemini 3.8 Flash) | boilerplate only | boilerplate only |
| 3 | QA verify | codex · `gpt-6-luna` | `--effort high` | `--effort high` |
| 3b | Adversarial tests | codex · `gpt-6.2-sol` | skipped | `--effort xhigh` |
| 4 | Risk review | Claude `pb-reviewer` subagent | `sonnet`, effort medium | session model, effort high |
| F | Fallback | codex · `gpt-6.2-sol` | `--effort xhigh` | `--effort xhigh` |
| V | Visual check (AC-19 only) | codex · `gpt-6.1-terra` | `--effort low` | — |

Assist gets only bounded files (Dockerfile, Compose, k6 scripts, README). Never Go logic:
Gemini Flash is fast but weaker at multi-step reasoning. Never licence or other verbatim
standard texts: Gemini's content filter blocks them as "copyrighted" (EV-21). Fetch those
deterministically (e.g. `api.github.com/licenses/mit`) instead.

## Why these models
- `gpt-6.2-sol`: listed as "fast, go-to model for coding".
- `gpt-6-luna`: "fast and affordable for easier tasks". QA verify is mechanical and needs thoroughness, so effort is high.
- `gpt-6.1-terra`: "visual understanding and computer use". Used only for dashboard screenshots.
