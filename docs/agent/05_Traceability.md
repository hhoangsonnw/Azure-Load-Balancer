# 05 Traceability Matrix

Every research question and NFR traces forward to acceptance criteria, backlog items,
experiments and evidence. Fill the **Evidence** column with EV IDs as items finish; never edit a
result after it is recorded. `make trace` (`rust/target/release/check-trace`) checks that every NFR, AC and PB ID
here exists and that none is missing.

## A. Research questions → work
| Source | Claim or question | AC | PB | Experiment | Evidence |
|---|---|---|---|---|---|
| H1 / RQ1 | HALB median paired P95 ≥ 10% below Least Requests under unequal capacity, ≥ 5 paired runs, success within 0.5 pp | AC-21, AC-27, AC-28, AC-29, AC-42 | PB-20, PB-24, PB-26, PB-27, PB-47 | E05 (local); E04 exploratory | EV-93, EV-94, EV-95 (weak-worker method only, partial), EV-124 (HALB policy built, no evaluation, partial), EV-197, EV-198, EV-201, EV-202 (PB-24 settings frozen, no evaluation), EV-216, EV-217, EV-219, EV-220, EV-221, EV-240, EV-241, EV-242 (E04 exploratory runs, no H1 claim), EV-243, EV-244 (E05 plan and build, no run yet), EV-247 (E05 pb27eval1 run, H1 not supported) |
| RQ2 | Which HALB components add value? | AC-28, AC-31, AC-50 | PB-29, PB-30 | E04, E05 ablations | EV-251, EV-252, EV-255, EV-256, EV-258 |
| HALB redesign (owner) | Can a redesigned HALB give reproducible, practically meaningful gains over Least Requests, P2C and fixed work accounting, without unacceptable regressions? | AC-64 | PB-59 | exploratory lab and simulator; validation item to follow | EV-261 |
| RQ3 | How long do detection and repair take? | AC-09, AC-30, AC-39, AC-40 | PB-11, PB-28, PB-42, PB-43 | E07 local + Azure, E08 | EV-41, EV-45, EV-46, EV-49 (local lab, partial), EV-248, EV-249, EV-250 (E07 local drills, AC-30 PASS) |
| RQ4 | Trade-offs across ingress paths (A vs B in Phase 2) | AC-40 | PB-43 | E10 (A vs B), E01/E06/E07 on Azure | |
| RQ5 | Does autoscaling lower cost per success? | — | — (Phase 3, EP-09) | E09 | |
| Baselines | Six policies behave as specified | AC-10, AC-14, AC-15, AC-21 | PB-09, PB-14, PB-15, PB-20 | E01–E04 | EV-37, EV-53, EV-58, EV-124 (partial), EV-239 (E01 and E02 run, PB-25) |
| Delivery | Estimates reviewed after P1.1 | AC-12 | PB-12 | — | EV-42 |
| Failure handling | Shared passive health works as designed and no baseline is silently weakened | AC-43, AC-44, AC-45, AC-46, AC-47, AC-48, AC-49, AC-51, AC-52, AC-53, AC-54, AC-55 | PB-20, PB-48, PB-49, PB-50, PB-51, PB-52, PB-53, PB-54 | PF1–PF6 pilots | EV-99 (forwarding deadline only, partial), EV-108, EV-124 (AC-54 only, partial), EV-147, EV-150, EV-151, EV-160, EV-166, EV-168, EV-170, EV-171, EV-173, EV-175, EV-176; EV-181 to EV-183 (PB-52 stage 4; three cases not shown, accepted) |
| Interactive lab (owner) | The lab can be watched and changed from a local page without touching measured work | AC-57, AC-58, AC-59, AC-60 | PB-57 | — | EV-205, EV-209, EV-210, EV-211 |
| Routing demo (owner) | A newcomer can see why each method picks a worker, without touching measured code | AC-61, AC-62, AC-63 | PB-58 | — | EV-222, EV-223, EV-224, EV-225, EV-226 |

## B. NFRs → work
| NFR | AC | PB | Evidence |
|---|---|---|---|
| NFR-01 | AC-13, AC-18, AC-28, AC-42, AC-47, AC-52 | PB-13, PB-17, PB-25, PB-26, PB-28, PB-29, PB-47, PB-50, PB-54 | EV-51, EV-88, EV-93, EV-95 (partial), EV-150, EV-151, EV-160, EV-166, EV-234, EV-237, EV-239, EV-240, EV-241, EV-242, EV-243, EV-244, EV-247, EV-248, EV-249, EV-250, EV-251, EV-252, EV-255 |
| NFR-02 | AC-16, AC-42, AC-47 | PB-16, PB-47, PB-50 | EV-80, EV-93, EV-95 (partial), EV-160, EV-166 |
| NFR-03 | AC-04, AC-17, AC-19, AC-26, AC-31, AC-42, AC-46 | PB-04, PB-17, PB-18, PB-23, PB-30, PB-44, PB-47, PB-49 | EV-25, EV-88, EV-93, EV-95 (partial), EV-112, EV-144, EV-147, EV-258 |
| NFR-04 | AC-18, AC-27, AC-29, AC-42, AC-47, AC-48, AC-49, AC-52, AC-56, AC-64 | PB-17, PB-24, PB-27, PB-47, PB-50, PB-51, PB-52, PB-54, PB-55, PB-56, PB-59 | EV-88, EV-93, EV-95 (partial), EV-137 (AC-56), EV-150, EV-151, EV-160, EV-166, EV-175, EV-176, EV-180, EV-181, EV-183, EV-195 (PB-56 switches built, partial), EV-197, EV-198, EV-201, EV-202 (PB-24 settings frozen, no evaluation), EV-216, EV-217, EV-219, EV-220, EV-221, EV-243, EV-244, EV-247 |
| NFR-05 | AC-14, AC-15, AC-21, AC-26, AC-28, AC-47, AC-48, AC-49, AC-50, AC-64 | PB-14, PB-15, PB-20, PB-23, PB-25, PB-26, PB-28, PB-29, PB-50, PB-51, PB-52, PB-59 | EV-53, EV-58, EV-124, EV-144 (partial), EV-160, EV-166, EV-175, EV-176, EV-180, EV-181, EV-183, EV-229, EV-237, EV-239, EV-240, EV-241, EV-242, EV-248, EV-249, EV-250, EV-251, EV-252, EV-255 |
| NFR-06 | AC-01, AC-16, AC-42 | PB-01, PB-16, PB-47 | EV-18, EV-80, EV-93, EV-95 (partial) |
| NFR-07 | AC-40 | PB-41, PB-43 | |
| NFR-08 | AC-40 | PB-41, PB-43 | |
| NFR-09 | AC-08, AC-09, AC-19 | PB-08, PB-11, PB-18 | EV-35, EV-41, EV-45, EV-46, EV-49, EV-112 |
| NFR-10 | AC-24, AC-30, AC-39 | PB-22, PB-28, PB-42 | EV-132 (partial: AC-24 and the no-refusal rule; failover is PB-28), EV-248, EV-249, EV-250 (AC-30 local E07 drills PASS) |
| NFR-11 | AC-07, AC-10, AC-43, AC-44, AC-51 | PB-07, PB-09, PB-48, PB-53 | EV-30, EV-37, EV-99 (partial), EV-108 |
| NFR-12 | AC-05, AC-43 | PB-05, PB-48 | EV-27, EV-108 |
| NFR-13 | AC-25 | PB-08, PB-22 | EV-35 (two probes, partial), EV-132, EV-133 (new-worker case deferred, OQ-97) |
| NFR-14 | AC-03, AC-11, AC-45, AC-51 | PB-03, PB-10, PB-48, PB-53 | EV-22, EV-39, EV-99 (partial), EV-108 |
| NFR-15 | AC-20, AC-22, AC-23 | PB-19, PB-21, PB-23 | EV-118, EV-129, EV-144 |
| NFR-16 | AC-34 | PB-33, PB-34, PB-35, PB-38 | |
| NFR-17 | AC-02, AC-34, AC-36 | PB-02, PB-33, PB-34, PB-35, PB-37, PB-38 | EV-21 (partial) |
| NFR-18 | AC-05, AC-46, AC-58, AC-62 | PB-04, PB-05, PB-06, PB-49, PB-57, PB-58 | EV-25, EV-27, EV-29, EV-147, EV-210, EV-211, EV-224 |
| NFR-19 | AC-37 | PB-39 | |
| NFR-20 | AC-34, AC-39 | PB-33, PB-34, PB-35, PB-38, PB-42 | |
| NFR-21 | AC-33 | PB-32 | EV-262 (partial: no tag yet, OQ-136 open) |
| NFR-22 | AC-38, AC-41 | PB-39, PB-40, PB-45, PB-46 | |
| NFR-23 | AC-02 | PB-02 (then every PB) | EV-21 (partial) |
| NFR-24 | AC-02 | PB-02 (then every PB) | EV-21 (partial) |
| NFR-25 | AC-06, AC-32, AC-35 | PB-06, PB-31, PB-36, PB-40 | EV-29, EV-260 (partial) |
| NFR-26 | AC-35 | PB-36, PB-40 | |
| NFR-27 | AC-43, AC-44, AC-45, AC-53, AC-54, AC-55 | PB-20, PB-48, PB-52 | EV-108, EV-124 (partial), EV-180, EV-181, EV-183 |
| NFR-28 | AC-29, AC-46, AC-50, AC-55 | PB-27, PB-29, PB-49, PB-52 | EV-147, EV-180, EV-181, EV-183, EV-243, EV-244, EV-247, EV-251, EV-252, EV-255 |
| NFR-29 | AC-51 | PB-53 | EV-99 |
| NFR-30 | AC-57 | PB-57 | EV-205, EV-209, EV-210, EV-211 |
| NFR-31 | AC-58, AC-59, AC-60, AC-61, AC-62, AC-63 | PB-57, PB-58 | EV-205, EV-209, EV-210, EV-211, EV-224, EV-225 |
