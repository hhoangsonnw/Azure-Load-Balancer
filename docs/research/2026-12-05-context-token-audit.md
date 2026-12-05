# Context and token audit (2026-12-05, EV-159)

Not auto-loaded. Claude Code 2.1.337. Evidence: the 16 most recent session transcripts of this project
(3,310 main requests) and their subagent transcripts; official docs for settings and prices.
Prices used (Sonnet 5.5, USD/MTok): input 2, 5 m write 2.50, 1 h write 4, read 0.10, output 10.
Dollar figures are API-equivalent estimates, not subscription usage. Codex and Antigravity are not measured.

## A. Summary
The main cost is long context: sessions grew to 270k-680k tokens and almost never compacted, so 81-98%
of cache reads came from requests above 150k. Cache hit rate is not the problem. Applied: compact at a
300k window, a session lifecycle rule, and a 62% cut of always-loaded project text.

## B. How context loads (before)
| Layer | When | Reaches | Size |
|---|---|---|---|
| System prompt, tool definitions | every request | all | not logged (remainder of the total: inferred) |
| `~/.claude/CLAUDE.md`, `CLAUDE.md`, `09`, `06`, `MEMORY.md` | session start, reload on compact | main, `pb-reviewer` (32 of 33 transcripts) | 46,454 chars, 36,629 of them `06` |
| Skill listing | session start | main | 30-35k chars |
| Deferred tool names, MCP instructions | session start | main | 24.5k + 19k chars |
| SessionStart hook text (superpowers, ponytail, adhd, trail) | session start | main | about 24k chars |
| `docs/agent/*`, blueprint, ADRs | on demand (grep, Read) | whoever reads | varies |
| Tool results | stay in history until compaction | that conversation | Bash 6.6M chars, Read 2.9M (incl. images), 16 sessions |
| Handoff file | `/handoff:pickup` | new session | about 2k chars |
| Orca worker spec | per dispatch | worker only | self-contained |

First request: 72k-86k tokens. Maximum per session: 232k-681k.

## C. Findings
| Sev | Finding | Evidence | Resolution |
|---|---|---|---|
| High | Compaction almost never runs on a 1M window | max context above; 0-2 compactions per session | `autoCompactWindow` 300000 |
| High | Long-lived sessions pay full rewrites after idle | 23 gaps over 1 h rewrote 6.25M of 16.9M write tokens (about $25 of $205) | Lifecycle rule in `CLAUDE.md` |
| Medium | `06` mixed live state with history | 36,629 chars: 14k answered OQs, 14k system notes, 3k session log | Split into `06`, `10`, `11` |
| Low | Unused plugin and connectors load everywhere | no `gtavi` skill call; Canva, Figma, HyperFrames, TinyFish, Drive, CoinDesk, runaway: no tool call | `gtavi` off here; connectors need `/mcp` (owner) |
| None | Subagent models | `pb-reviewer` on Sonnet (11 runs high, 12 medium), `web-fetch` on Haiku; reviewer about 11% of API-equivalent cost | No change |
| None | Reviewer cache TTL 1 h | 2.03M of 5.76M writes followed gaps over 5 m; modelled 1 h about $15.1 against $14.4 at 5 m | Rejected |
| None | Orca JSON filtering | 34 unfiltered calls, 12.5k chars; large results are chained commands | No change |
| None | Handoff and recovery | 10 consumed handoffs, 1.6-2.4k chars, with next action, reads, state, constraints | No change |

Reconciliation with the owner's `/usage` figures: 63.1M reads $6.3 + 1.5M writes $6.0 + output $1.8 =
about $14.1 against $13.49 shown. Over the 16 sessions: reads 51%, writes 33%, output 16% of $205.
The `/usage` percentages overlap and are not additive.

## D. Changes
| File | Change |
|---|---|
| `docs/agent/06_Current_State.md` | Live state, short index, warnings, 20 open OQs |
| `docs/agent/10_Answered_Questions.md` (new) | 89 answered OQ rows, verbatim |
| `docs/agent/11_System_Notes.md` (new) | "What exists" and "Last session", verbatim |
| `scripts/check_trace.py` | OQ definitions may be in `06` or `10`; duplicates still fail |
| `CLAUDE.md` | On-demand lookup of `10`/`11`, Done step 4, Sessions, Compact instructions, history row |
| orchestrator `SKILL.md` | Planner greps `10`/`11`; new recording places; handoff and clear after an item |
| `.claude/agents/pb-reviewer.md` | Reviewer greps `10`/`11` |
| `.claude/settings.json` | `autoCompactWindow: 300000` |
| `.claude/settings.local.json` (not in git) | `gtavi-claudecode` disabled for this project |
| `docs/agent/07_Evidence_Log.md` | EV-159 |

## E. Before and after
| Measure | Before | After | Kind |
|---|---|---|---|
| Always-loaded instruction files | 46,454 chars | 17,426 chars | measured |
| `06` | 36,629 chars | 6,411 chars | measured |
| `gtavi` plugin in this project | enabled | disabled (`claude plugin list`) | measured |
| 16 sessions with a 300k window | $205 | $156 (-24%), 22 compactions | replay estimate |
| same, 250k / 200k | | $153 (-25%), 32 / $152 (-26%), 51 | replay estimate |
| State split and plugin | | about 2-3% | estimate |
| Connectors off through `/mcp` | | about 4k tokens per request, about 1% | estimate, not applied |

The replay assumes a 20k summary, 8k output per compaction and no re-reading afterwards, so real savings
are likely lower. 300k was chosen because smaller windows add many compactions for 1-2 points.
Savings overlap; do not add them. No after-change session has been measured yet.

## F. Quality
- Unchanged: models, effort, reviewer independence, stages, ACs, NFRs, owner rules.
- Risk: limitations and decisions are no longer auto-loaded. Mitigation: required grep in `CLAUDE.md`, the
  planner and the reviewer, plus warnings kept in `06`. Not yet exercised in a live PB.
- Risk: compaction can drop detail. Mitigation: Compact instructions; raise the window if it does.
- Checked: `check_trace.py` OK; a duplicated OQ is reported; lines moved verbatim; grep finds `PB-51`,
  `lrt`, `OQ-103`, `passive_health`.
- Not run: `go test` and `make check` (CPU load during the campaign; no Go code changed), a live
  orchestrator run, handoff save/pickup round trip, `/context` in a fresh session.

## G. Daily workflow
1. One session per PB item. End: `/handoff:save`, `/clear`. Next: `/handoff:pickup`.
2. Waiting under 1 h: stay. Longer: save the handoff first and return fresh.
3. At a checkpoint in a long item: `/compact` with what to keep.
4. Record new system detail in `11`, answered questions in `10`; keep `06` short.

## H. Open
1. In a fresh session run `/context`: confirm the 300k window and the new memory-file size.
2. `/mcp`: switch off unused claude.ai connectors for this project; keep Claude Docs.
3. Hook text at session start (about 6k tokens) is personal preference; trimming it is optional.
4. Risky-tier review runs on the session model (Sonnet). A stronger model is a quality and cost choice.
5. Compare `/usage` after two or three items; revisit the window then.
6. Commit these changes on their own after the campaign ends, before PB-50 records results: `07`,
   `06` and `CLAUDE.md` are shared with that work. Leave `.gitignore` and `results/` out.

## I. Rollback
Originals: `~/.claude/backups-harness-2026-12-05/`. Before any commit and with no later edits to them:
`git checkout HEAD -- CLAUDE.md docs/agent/06_Current_State.md docs/agent/07_Evidence_Log.md scripts/check_trace.py .claude/settings.json .claude/agents/pb-reviewer.md .claude/skills/cloudadapt-orchestrator/SKILL.md`
then delete `10`, `11` and this report, and copy `settings.local.json` back from the backup.
If the files changed since, revert by hand from the backup instead. For settings only: delete the
`autoCompactWindow` line or the `enabledPlugins` entry.
