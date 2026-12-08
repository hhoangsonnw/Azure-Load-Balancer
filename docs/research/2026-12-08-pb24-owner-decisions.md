# PB-24: owner review of the freeze (2026-12-08, EV-207; AC-27, NFR-01, NFR-04)

Owner's preliminary decisions after reading the overnight handover. PB-24 and PB-56 are accepted as
engineering milestones. All calibration evidence and the history of the frozen files are kept.
**No file under `config/frozen/` has changed.** No new measurement has been taken.

| # | Subject | Decision | Still to do |
|---|---|---|---|
| 1 | Cost units 1 / 14 / 1 | Accepted as low-load relative CPU-demand estimates. | State with them: they depend on the request rate and do not measure total resource use. |
| 2 | Concurrent capacity 7 | **Not accepted** as a reliable saturation reference: the knee threshold is close to ordinary `light` variation. | Bounded amendment with fresh confirmation runs, thresholds and stopping rules fixed first, not tuned against HALB's comparative results. Needs approval before it runs. |
| 3 | `lrt` sweep at 1,000 requests/s, 200 VUs | Accepted. Limit: it does not show the best factor at higher load. | State the limit with the value. |
| 4 | EWMA alpha | **Amendment to the selection rule, authorised by the owner:** one common value, 0.2, for plain `lrt` and `lrt-decay`, because the gain measured at 0.1 is inside run-to-run variation. | Plain-`lrt` files still say 0.1. Change them as a new freeze that records old and new hashes. |
| 5 | Smooth weighted RR weights | 8 / 17 / 17 with the weak worker; equal weights with equal workers. | None. |
| 6 | Added ablation files | Accepted, subject to a check. | Check contents, hashes and that each file differs only where intended. |
| 7 | OQ-125, OQ-126 (loads) | Resolve before PB-25. Keep sustainable worker capacity apart from testbed and generator limits. Do not lower offered load to hide poor `lrt` behaviour. | Propose a rule, fixed in advance, for a policy that cannot sustain the common load, separating an invalid measurement from real inability. |
| 8 | Suspected `lrt` traffic concentration | Investigate from existing assignment logs and per-worker measurements first. Do not change the baseline to improve its results. | Analysis, before any implementation proposal. |

Order set by the owner: finish PB-57 with its security, isolation, functional and visual verification, then
present a proposal for items 2, 4, 6, 7 and 8. No extensive campaign and no PB-25 without approval.
