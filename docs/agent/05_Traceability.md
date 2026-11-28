# 05 Traceability Matrix

Every research question and NFR traces forward to acceptance criteria, backlog items,
experiments and evidence. Fill the **Evidence** column with EV IDs as items finish; never edit a
result after it is recorded. `python3 scripts/check_trace.py` checks that every NFR, AC and PB ID
here exists and that none is missing.

## A. Research questions → work
| Source | Claim or question | AC | PB | Experiment | Evidence |
|---|---|---|---|---|---|
| H1 / RQ1 | HALB median paired P95 ≥ 10% below Least Requests under unequal capacity, ≥ 5 paired runs, success within 0.5 pp | AC-21, AC-27, AC-29, AC-42 | PB-20, PB-24, PB-27, PB-47 | E05 (local) | |
| RQ2 | Which HALB components add value? | AC-28, AC-31 | PB-29, PB-30 | E04, E05 ablations | |
| RQ3 | How long do detection and repair take? | AC-09, AC-30, AC-39 | PB-11, PB-28, PB-42 | E07 local + Azure, E08 | |
| RQ4 | Trade-offs across ingress paths (A vs B in Phase 2) | AC-40 | PB-43 | E10 (A vs B), E01/E06/E07 on Azure | |
| RQ5 | Does autoscaling lower cost per success? | — | — (Phase 3, EP-09) | E09 | |
| Baselines | Six policies behave as specified | AC-10, AC-14, AC-15, AC-21 | PB-09, PB-14, PB-15, PB-20 | E01–E04 | |

## B. NFRs → work
| NFR | AC | PB | Evidence |
|---|---|---|---|
| NFR-01 | AC-13, AC-18, AC-28, AC-42 | PB-13, PB-17, PB-25, PB-47 | |
| NFR-02 | AC-16, AC-42 | PB-16, PB-47 | |
| NFR-03 | AC-04, AC-17, AC-19, AC-26, AC-31, AC-42 | PB-04, PB-17, PB-18, PB-23, PB-30, PB-47 | |
| NFR-04 | AC-18, AC-27, AC-29, AC-42 | PB-17, PB-24, PB-27, PB-47 | |
| NFR-05 | AC-14, AC-15, AC-21, AC-26, AC-28 | PB-14, PB-15, PB-20, PB-23, PB-25 | |
| NFR-06 | AC-01, AC-16, AC-42 | PB-01, PB-16, PB-47 | |
| NFR-07 | AC-40 | PB-41, PB-43 | |
| NFR-08 | AC-40 | PB-41, PB-43 | |
| NFR-09 | AC-08, AC-09 | PB-08, PB-11 | |
| NFR-10 | AC-24, AC-30, AC-39 | PB-22, PB-28, PB-42 | |
| NFR-11 | AC-07, AC-10 | PB-07, PB-09 | |
| NFR-12 | AC-05 | PB-05 | |
| NFR-13 | AC-25 | PB-22 | |
| NFR-14 | AC-03, AC-11 | PB-03, PB-10 | |
| NFR-15 | AC-20, AC-22, AC-23 | PB-19, PB-21 | |
| NFR-16 | AC-34 | PB-34, PB-35 | |
| NFR-17 | AC-02, AC-34, AC-36 | PB-02, PB-34, PB-37 | |
| NFR-18 | AC-05 | PB-05 | |
| NFR-19 | AC-37 | PB-39 | |
| NFR-20 | AC-34, AC-39 | PB-35, PB-42 | |
| NFR-21 | AC-33 | PB-32 | |
| NFR-22 | AC-38, AC-41 | PB-39, PB-46 | |
| NFR-23 | AC-02 | PB-02 (then every PB) | |
| NFR-24 | AC-02 | PB-02 (then every PB) | |
| NFR-25 | AC-06, AC-32, AC-35 | PB-06, PB-31, PB-36 | |
| NFR-26 | AC-35 | PB-36 | |
