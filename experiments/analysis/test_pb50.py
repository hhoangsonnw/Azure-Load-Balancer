import json
import os
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

import pb50


def ev(kind, when, backend="worker1", **extra):
    return {"event": kind, "time": f"2026-01-01T00:00:{when:02d}Z", "backend": backend, **extra}


def record(setting="f2-c2000", scenario="pf6", policy="rr", seed=201, events=None, p95=1.0, aa=False):
    run={"id":f"test-{scenario}-{policy}-{setting}-{seed}","setting":setting,"scenario":scenario,"policy":policy,"seed":seed,"aa":aa,"o":1.0,"u":2.0}
    return {"run":run,"events":events or [],"F":.01,"attempts":100,"successes":99,"p95":p95}


class PB50PlanTests(unittest.TestCase):
    def test_proxy_configs_only_add_passive_health(self):
        base=json.loads(Path(pb50.ROOT,"config/proxy.compose.json").read_text())
        for f in (2,3,5):
            for c in (2000,5000,10000):
                cfg=json.loads(Path(pb50.ROOT,f"config/pb50/proxy-f{f}-c{c}.json").read_text())
                passive=cfg.pop("passive_health")
                self.assertEqual(cfg,base)
                self.assertEqual(passive,{"consecutive_failures":f,"cooldown_ms":c,"max_ejected":1})

    def test_burst_worker_configs_set_error_count_only(self):
        base=json.loads(Path(pb50.ROOT,"config/worker.fault-sample.json").read_text())
        for n in (1,2,3,5):
            cfg=json.loads(Path(pb50.ROOT,f"config/pb50/worker-burst{n}.json").read_text())
            self.assertEqual({k:v for k,v in cfg.items() if k!="workload_fault"},{k:v for k,v in base.items() if k!="workload_fault"})
            self.assertEqual(cfg["workload_fault"],{"profile":"error","error_count":n})

    def test_planned_run_configs_match_scenario_for_both_stages(self):
        proxy_base=json.loads(Path(pb50.ROOT,"config/proxy.compose.json").read_text())
        stages=(pb50.plan("screening"),pb50.plan("selection",pb50.SETTINGS[1:5]))
        for runs in stages:
            for run in runs:
                with self.subTest(stage=run["stage"],scenario=run["scenario"],setting=run["setting"]):
                    worker=json.loads(Path(pb50.ROOT,run["worker_config"]).read_text())
                    fault=worker.get("workload_fault")
                    if run["scenario"] in ("pf1","pf2","pf5"):
                        self.assertEqual(fault,{"profile":"error"})
                        self.assertNotIn("error_count",fault)
                    elif run["scenario"]=="pf3a":
                        self.assertEqual(fault,{"profile":"error","error_count":1})
                    elif run["scenario"] in pb50.BURSTS:
                        self.assertEqual(fault,{"profile":"error","error_count":int(run["scenario"][-1])})
                    else:
                        self.assertEqual(run["scenario"],"pf6")
                        self.assertNotIn("workload_fault",worker)

                    proxy=json.loads(Path(pb50.ROOT,run["settings_config"]).read_text())
                    if run["setting"]=="off":
                        self.assertEqual(proxy,proxy_base)
                        self.assertNotIn("passive_health",proxy)
                    else:
                        passive=proxy.pop("passive_health")
                        f=int(run["setting"][1:].split("-")[0])
                        c=int(run["setting"].split("c")[1])
                        self.assertEqual(proxy,proxy_base)
                        self.assertEqual(passive,{"consecutive_failures":f,"cooldown_ms":c,"max_ejected":1})

    def test_counts(self):
        self.assertEqual(len(pb50.plan("screening")),170)
        self.assertEqual(len(pb50.plan("selection",pb50.SETTINGS[1:5])),515)

    def test_pf6_aa_positions_are_shuffled_with_runs(self):
        positions = []
        for seed in range(201, 206):
            pf6 = [run for run in pb50.plan("selection", pb50.SETTINGS[1:5])
                   if run["scenario"] == "pf6" and run["seed"] == seed]
            self.assertEqual(sum(run["aa"] for run in pf6), len(pb50.POLICIES))
            positions.append(tuple(i for i, run in enumerate(pf6) if run["aa"]))
        self.assertGreater(len(set(positions)), 1)

    def test_seed_draws_shared_across_runs(self):
        runs=pb50.plan("screening")
        values={(r["o"],r["u"]) for r in runs if r["seed"]==101}
        self.assertEqual(len(values),1)
        self.assertEqual(next(iter(values)),pb50.fault_parameters(101))

    def test_fault_strings(self):
        o,u=.123,4.5
        self.assertEqual(pb50.faults_for("pf1",o,u),"worker1:start:end")
        self.assertEqual(pb50.faults_for("pf2",o,u),"worker1:5.123:39.623")
        self.assertEqual(pb50.faults_for("pf3a",o,u).count("worker1:"),10)
        self.assertEqual(pb50.faults_for("pf3b3",o,u),"worker1:5.123:6.123,worker1:30.123:31.123")
        self.assertEqual(pb50.faults_for("pf5",o,u).count("worker"),3)
        self.assertEqual(pb50.faults_for("pf6",o,u),"")

    def test_retry_stop_and_resume(self):
        with tempfile.TemporaryDirectory() as d:
            folder=Path(d,"run");folder.mkdir();(folder/"checks.json").write_text('{"run_valid":true}')
            self.assertTrue(pb50.valid_folder(folder))
            (folder/"checks.json").write_text('{"run_valid":false}')
            self.assertFalse(pb50.valid_folder(folder))
        base=pb50.run_id("screening","pf1","rr","off",101)
        again=pb50.run_id("screening","pf1","rr","off",101,retry="r1")
        self.assertNotEqual(base,again)
        with self.assertRaisesRegex(RuntimeError,"invalid runs"):
            pb50.require_retry_success(base,again,False)

    def test_exposure_and_repeat_selection(self):
        run={"scenario":"pf3b3","setting":"f3-c2000"}
        burst=[ev("fault_injected",5),ev("fault_cleared",6,received=4,failed=3),ev("fault_injected",30),ev("fault_cleared",31,received=3,failed=3)]
        self.assertTrue(pb50.exposed(run,burst))
        self.assertFalse(pb50.exposed(run,burst[:3]+[ev("fault_cleared",31,received=1,failed=1)]))
        insufficient=burst[:3]+[ev("fault_cleared",31,received=1,failed=1)]
        block=[record(setting="f3-c2000",scenario="pf3b3",events=insufficient),
               record(setting="off",scenario="pf3b3",events=burst)]
        repeats=pb50.exposure_repeat_targets(block,set())
        self.assertEqual(len(repeats),1)
        self.assertEqual({r["setting"] for r in repeats[0][1]},{"f3-c2000","off"})
        self.assertEqual(pb50.exposure_repeat_targets(block,{"f3-c2000"}),[])

    def test_lrt_pf2_insufficient_gives_no_repeat_or_stop(self):
        run={"id":"lrt-zero","scenario":"pf2","policy":"lrt","setting":"f2-c2000","seed":201}
        insufficient={"run":run,"events":[ev("fault_cleared",6,received=0,failed=0)]}
        self.assertEqual(pb50.exposure_repeat_targets([insufficient],set()),[])
        self.assertEqual(pb50.unrejected_insufficient([insufficient],set()),[])

    def test_lrt_pf1_zero_x0_excludes_whole_group_but_rr_lr_still_repeat(self):
        group=[]
        for setting in ("off", "f5-c2000"):
            for policy in ("rr", "lr", "lrt"):
                run={"id":f"{setting}-{policy}","scenario":"pf1","policy":policy,
                     "setting":setting,"seed":203}
                received=0 if setting=="off" and policy=="lrt" else 1
                group.append({"run":run,"events":[ev("fault_cleared",6,received=received,failed=1)]})
        self.assertEqual(pb50.exposure_repeat_targets(group,set()),[])
        self.assertEqual(pb50.unrejected_insufficient(group,set()),[])
        for policy in ("rr", "lr"):
            only_run=next(r for r in group if r["run"]["policy"]==policy and r["run"]["setting"]=="off")
            only_run["events"]=[ev("fault_cleared",6,received=0,failed=0)]
            self.assertEqual(len(pb50.exposure_repeat_targets([only_run],set())),1)
            self.assertEqual(pb50.unrejected_insufficient([only_run],set()),[only_run["run"]["id"]])

    def test_lrt_pf1_partial_x1_resume_skips_group_and_runs_next_plan_item(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);results=root/"results/raw";results.mkdir(parents=True)
            (results/"pb50b-screening-score.json").write_text('{"advanced":["f2-c2000","f3-c5000","f5-c2000","f5-c5000"]}')
            settings=("off","f2-c2000","f3-c5000","f5-c2000","f5-c5000")
            runs=[pb50.make_run("selection","pf1","lrt",s,203,1,2,prefix="pb50b") for s in settings]
            following=pb50.make_run("selection","pf1","rr","off",204,1,2,prefix="pb50b")
            planned=[*runs,following]
            events_by_id={};x1_ids=[]
            for run in runs:
                folder=results/run["id"];folder.mkdir();(folder/"checks.json").write_text('{"run_valid":true}')
                events_by_id[run["id"]]=[ev("fault_cleared",6,received=0 if run["setting"]=="f5-c2000" else 1)]
                x1=pb50.run_id("selection","pf1","lrt",run["setting"],203,exposure="x1",prefix="pb50b")
                x1_folder=results/x1;x1_folder.mkdir();(x1_folder/"checks.json").write_text('{"run_valid":true}')
                x1_ids.append(x1)
            executed=[]
            def execute(command,env):
                executed.append(command["id"])
                folder=Path(env["root"])/env["results"]/command["id"];folder.mkdir(parents=True)
                (folder/"checks.json").write_text('{"run_valid":true}')
                events_by_id[command["id"]]=[ev("fault_cleared",6,received=1)]
            with patch.object(pb50,"plan",return_value=planned),patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=execute),patch.object(pb50,"load_run",side_effect=lambda folder:{"events":events_by_id[Path(folder).name]}):
                pb50.run_stage("selection",directory,"results/raw","pb50b",None)
            self.assertEqual(executed,[following["id"]])
            self.assertTrue(all((results/run_id).exists() for run_id in x1_ids))

    def test_lrt_pf5_received_zero_skips_repeat_and_stop_but_rr_lr_do_not(self):
        for policy in ("rr", "lr", "lrt"):
            run={"id":f"pf5-{policy}-zero","scenario":"pf5","policy":policy,
                 "setting":"f5-c2000","seed":201}
            insufficient={"run":run,"events":[ev("fault_cleared",6,received=0,failed=0),
                                                   ev("fault_cleared",16,received=1,failed=1)]}
            if policy == "lrt":
                self.assertEqual(pb50.exposure_repeat_targets([insufficient],set()),[])
                self.assertEqual(pb50.unrejected_insufficient([insufficient],set()),[])
            else:
                self.assertEqual(pb50.exposure_repeat_targets([insufficient],set()),[(("pf5",policy,201),[run])])
                self.assertEqual(pb50.unrejected_insufficient([insufficient],set()),[run["id"]])

    def test_lrt_pf5_only_ignores_underexposure_caused_by_received_zero(self):
        run={"id":"pf5-lrt-missing","scenario":"pf5","policy":"lrt","setting":"f5-c2000","seed":201}
        zero_caused={"run":run,"events":[ev("fault_cleared",6,received=0,failed=0),
                                            ev("fault_cleared",16,received=1,failed=1)]}
        other_cause={"run":dict(run,id="pf5-lrt-other"),"events":[ev("fault_cleared",6,received=1,failed=1),
                                                                       ev("fault_cleared",16,received=1,failed=1)]}
        self.assertEqual(pb50.exposure_repeat_targets([zero_caused],set()),[])
        self.assertEqual(pb50.unrejected_insufficient([zero_caused],set()),[])
        self.assertEqual(pb50.exposure_repeat_targets([other_cause],set()),[(('pf5','lrt',201),[other_cause['run']])])
        self.assertEqual(pb50.unrejected_insufficient([other_cause],set()),["pf5-lrt-other"])

    def test_pf5_lrt_partial_x1_resume_skips_repeats_and_continues(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);results=root/"results/raw";results.mkdir(parents=True)
            (results/"pb50b-screening-score.json").write_text('{"advanced":["f2-c2000","f3-c5000","f5-c2000","f5-c5000"]}')
            settings=("off","f2-c2000","f3-c5000","f5-c2000","f5-c5000")
            runs=[pb50.make_run("selection","pf5","lrt",setting,201,1,2,prefix="pb50b") for setting in settings]
            previous=pb50.make_run("selection","pf1","rr","off",201,1,2,prefix="pb50b")
            following=pb50.make_run("selection","pf5","rr","f2-c2000",201,1,2,prefix="pb50b")
            planned=[previous,*runs,following]
            previous_folder=results/previous["id"];previous_folder.mkdir()
            (previous_folder/"checks.json").write_text('{"run_valid":true}')
            previous_repeat=pb50.run_id("selection","pf1","rr","off",201,exposure="x1",prefix="pb50b")
            previous_retry=pb50.run_id("selection","pf1","rr","off",201,retry="r1",exposure="x1",prefix="pb50b")
            for run_id,valid in ((previous_repeat,False),(previous_retry,True)):
                folder=results/run_id;folder.mkdir()
                (folder/"checks.json").write_text('{"run_valid":true}' if valid else '{"run_valid":false}')
            for run in runs:
                folder=results/run["id"];folder.mkdir()
                (folder/"checks.json").write_text('{"run_valid":true}')
            # The last setting had an invalid r0-x0 and a valid r1-x0.
            last=results/runs[-1]["id"]
            (last/"checks.json").write_text('{"run_valid":false}')
            retry_id=pb50.run_id("selection","pf5","lrt",settings[-1],201,retry="r1",prefix="pb50b")
            retry_folder=results/retry_id;retry_folder.mkdir()
            (retry_folder/"checks.json").write_text('{"run_valid":true}')
            # Mirror the partial x1 state: invalid/valid pairs for three settings,
            # one valid x1, and no x1 for the final setting.
            x1_ids=[]
            for setting in settings[:3]:
                for retry in ("r0","r1"):
                    run_id=pb50.run_id("selection","pf5","lrt",setting,201,retry=retry,exposure="x1",prefix="pb50b")
                    folder=results/run_id;folder.mkdir()
                    (folder/"checks.json").write_text('{"run_valid":false}' if retry=="r0" else '{"run_valid":true}')
                    x1_ids.append(run_id)
            run_id=pb50.run_id("selection","pf5","lrt",settings[3],201,exposure="x1",prefix="pb50b")
            folder=results/run_id;folder.mkdir()
            (folder/"checks.json").write_text('{"run_valid":true}')
            x1_ids.append(run_id)
            executed=[];events_by_id={previous["id"]:[ev("fault_cleared",6,received=0)],
                                      previous_retry:[ev("fault_cleared",6,received=1)]}
            for run in runs:
                events_by_id[run["id"]]=[ev("fault_cleared",6,received=0 if run["setting"]=="f5-c5000" else 1),
                                          ev("fault_cleared",16,received=1),ev("fault_cleared",26,received=1)]
            events_by_id[retry_id]=events_by_id[runs[-1]["id"]]
            def execute(command,env):
                executed.append(command["id"])
                folder=Path(env["root"])/env["results"]/command["id"];folder.mkdir(parents=True,exist_ok=True)
                (folder/"checks.json").write_text('{"run_valid":true}')
                events_by_id[command["id"]]=[ev("fault_cleared",6,received=1),ev("fault_cleared",16,received=1),ev("fault_cleared",26,received=1)]
                return 0
            loader=lambda folder:{"events":events_by_id[Path(folder).name]}
            with patch.object(pb50,"plan",return_value=planned),patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=execute),patch.object(pb50,"load_run",side_effect=loader):
                pb50.run_stage("selection",directory,"results/raw","pb50b",None)
            self.assertEqual(executed,[following["id"]])
            self.assertTrue(all((results/run_id).exists() for run_id in x1_ids))

    def test_rr_pf2_insufficient_still_repeats(self):
        run={"id":"rr-zero","scenario":"pf2","policy":"rr","setting":"f2-c2000","seed":201}
        insufficient={"run":run,"events":[ev("fault_cleared",6,received=0,failed=0)]}
        targets=pb50.exposure_repeat_targets([insufficient],set())
        self.assertEqual(targets[0][1],[run])
        self.assertEqual(pb50.unrejected_insufficient([insufficient],set()),["rr-zero"])

    def test_burst_overrun_fails_scoring_and_exposure_check_with_run_id(self):
        run=pb50.make_run("screening","pf3a","rr","off",101,1,1)
        events=[ev("fault_injected",5),ev("fault_cleared",6,received=2,failed=2)]
        with self.assertRaisesRegex(ValueError,run["id"]):
            pb50.exposed(run,events)
        rec=record(scenario="pf3a",events=events)
        rec["run"]["id"]=run["id"]
        with self.assertRaisesRegex(ValueError,run["id"]):
            pb50.score_values([rec],"screening")

    def test_selection_exposure_rejection_does_not_require_p95(self):
        rec=record(scenario="pf6",events=[ev("ejected",2)])
        rec.pop("p95")
        rejected,_=pb50.rejected_settings([rec],"selection")
        self.assertIn("X-1",[item["rule"] for item in rejected["f2-c2000"]])

    def test_selection_allows_one_to_four_advanced_settings(self):
        for count,want in ((1,215),(2,315),(4,515)):
            with self.subTest(count=count):
                self.assertEqual(len(pb50.plan("selection",pb50.SETTINGS[1:count+1])),want)
        with self.assertRaisesRegex(ValueError,"one to four"):
            pb50.plan("selection",[])

    def test_rejected_insufficient_exposure_is_not_repeated(self):
        insufficient=[ev("fault_injected",5),ev("fault_cleared",6,received=1,failed=1),
                      ev("fault_injected",30),ev("fault_cleared",31,received=1,failed=1)]
        remaining=[record(setting="f3-c2000",scenario="pf3b3",events=insufficient)]
        self.assertEqual(pb50.unrejected_insufficient(remaining,{"f3-c2000"}),[])

    def test_original_run_rejection_survives_repeat_scoring(self):
        original=record(setting="f2-c2000",scenario="pf6",events=[ev("ejected",2)])
        repeated=record(setting="f2-c2000",scenario="pf6",events=[])
        repeated["run"]["id"]="repeat-x1"
        rows={"f2-c2000":{"rejections":[]}}
        pb50.merge_rejections(rows,{},[original,repeated],"selection")
        self.assertEqual(rows["f2-c2000"]["rejections"][0]["rule"],"X-1")

    def test_execute_refuses_existing_driver_log(self):
        with tempfile.TemporaryDirectory() as d:
            run=pb50.make_run("screening","pf1","rr","off",101,1,1,prefix="safe")
            logs=Path(d,"results/raw")
            logs.mkdir(parents=True)
            log=logs/(run["id"]+".driver.log")
            log.write_text("preserve me")
            with self.assertRaisesRegex(FileExistsError,"refusing to overwrite"):
                pb50.execute(run,{"root":d,"results":"results/raw"})
            self.assertEqual(log.read_text(),"preserve me")

    def test_real_driver_forwards_signals_waits_for_cleanup_and_resume_skips_run(self):
        for delivery in ("driver", "process-group"):
            with self.subTest(delivery=delivery), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                run = pb50.make_run("screening", "pf6", "rr", "off", 101, 1, 1, prefix="signal")
                result = json.dumps(run)
                driver = "\n".join((
                    "import json, sys",
                    f"sys.path.insert(0, {str(Path(pb50.__file__).parent)!r})",
                    "import pb50",
                    f"run = json.loads({result!r})",
                    "pb50.plan = lambda *args: [run]",
                    "pb50.host_ready = lambda: (True, 'ready')",
                    f"pb50.run_stage('screening', {str(root)!r}, 'results/raw', 'signal', run['id'])",
                ))
                pilot = root / "pilot"
                pilot.write_text("\n".join((
                    "import os, pathlib, signal, sys, time",
                    "results = pathlib.Path(os.environ['RESULTS'])",
                    "run_id = sys.argv[1]",
                    "with (results / 'pilot-count').open('a') as count: count.write('run\\n')",
                    "def cleanup(signum, frame):",
                    "    (results / 'cleanup-started').write_text('started')",
                    "    time.sleep(2)",
                    "    folder = results / run_id",
                    "    folder.mkdir(parents=True, exist_ok=True)",
                    "    (folder / 'checks.json').write_text('{\"run_valid\":true}')",
                    "    (results / 'cleanup-done').write_text('done')",
                    "    raise SystemExit(0)",
                    "for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP): signal.signal(sig, cleanup)",
                    "(results / 'pilot-ready').write_text('ready')",
                    "time.sleep(30)",
                )))
                env = dict(os.environ, PILOT_COMMAND=f"{sys.executable} {pilot}")
                child = subprocess.Popen([sys.executable, "-c", driver], cwd=root, env=env,
                                         start_new_session=True, stdout=subprocess.PIPE,
                                         stderr=subprocess.PIPE, text=True)
                results = root / "results/raw"
                deadline = time.monotonic() + 5
                while not (results / "pilot-ready").exists() and time.monotonic() < deadline:
                    time.sleep(.02)
                self.assertTrue((results / "pilot-ready").exists())
                if delivery == "driver":
                    child.send_signal(signal.SIGTERM)
                else:
                    os.killpg(child.pid, signal.SIGTERM)
                _, driver_stderr = child.communicate(timeout=8)
                self.assertNotEqual(child.returncode, 0, driver_stderr)
                self.assertTrue((results / "cleanup-started").exists())
                self.assertTrue((results / "cleanup-done").exists())
                self.assertTrue((results / run["id"] / "checks.json").exists())
                resumed = subprocess.run([sys.executable, "-c", driver], cwd=root, env=env,
                                          capture_output=True, text=True, timeout=5)
                self.assertEqual(resumed.returncode, 0, resumed.stderr)
                self.assertEqual((results / "pilot-count").read_text().splitlines(), ["run"])

    def test_repeated_block_scores_only_repeats_without_original_row(self):
        run=pb50.make_run("selection","pf2","rr","f2-c2000",201,1,2)
        candidates=pb50.score_candidate_ids(run,"pb50",True)
        self.assertEqual(candidates,[pb50.run_id("selection","pf2","rr","f2-c2000",201,retry="r1",exposure="x1"),
                                     pb50.run_id("selection","pf2","rr","f2-c2000",201,retry="r0",exposure="x1")])
        self.assertTrue(all("-x1" in candidate for candidate in candidates))

    def test_raw_results_reads_root_run_table(self):
        with tempfile.TemporaryDirectory() as d:
            Path(d,"results").mkdir()
            Path(d,"results/runs.csv").write_text("run_id\n")
            with self.assertRaisesRegex(ValueError,"missing planned scored run"):
                pb50.score_stage("screening",d,"results/raw","rawtest")

    def test_score_rejects_missing_planned_component(self):
        with self.assertRaisesRegex(ValueError,"missing pf1/lr F value"):
            pb50.score_values([record(scenario="pf1")],"screening")

    def test_lrt_pf2_group_left_out_of_F_and_R_for_every_setting_while_rejections_stay(self):
        records=[]
        f_values={"off":{"pf1":{"rr":.1,"lr":.2,"lrt":.3},"pf2":{"rr":.4,"lr":.5,"lrt":.9}},
                  "f2-c2000":{"pf1":{"rr":.2,"lr":.2,"lrt":.2},"pf2":{"rr":.2,"lr":.2,"lrt":.8}}}
        for setting in ("off","f2-c2000"):
            for scenario in ("pf1","pf2"):
                for policy in pb50.POLICIES:
                    events=[]
                    if scenario=="pf2":
                        received=0 if setting=="off" and policy=="lrt" else 1
                        events=[ev("readiness_changed",0,ready=True),ev("fault_cleared",1,received=received,failed=1)]
                        if policy in ("rr","lr") or (policy=="lrt" and received):
                            events.extend([ev("ejected",2),ev("closed",7)])
                        if setting=="off" and policy=="lrt":events.append(ev("ejected",2))
                    rec=record(setting=setting,scenario=scenario,policy=policy,seed=201,events=events)
                    rec["F"]=f_values[setting][scenario][policy]
                    records.append(rec)
            for scenario in pb50.BURSTS:
                for policy in ("rr","lr"):
                    events=[ev("readiness_changed",0,ready=True),ev("fault_cleared",1,received=1,failed=1),
                            ev("fault_cleared",31,received=1,failed=1)]
                    records.append(record(setting=setting,scenario=scenario,policy=policy,seed=201,events=events))
        rows,rejected,_=pb50.score_values(records,"screening")
        self.assertAlmostEqual(rows["off"]["F"],.3)
        self.assertAlmostEqual(rows["f2-c2000"]["F"],.2)
        self.assertAlmostEqual(rows["off"]["R"],rows["f2-c2000"]["R"])
        self.assertIn("X-4",[item["rule"] for item in rejected["off"]])
        self.assertIn("X-4",[item["rule"] for item in rows["off"]["rejections"]])
        summary=pb50.lrt_pf2_exposure_summary(records)
        self.assertEqual(summary["counted_seeds"],0)
        self.assertEqual(summary["left_out_groups"],[{"scenario":"pf2","policy":"lrt","seed":201,
            "runs":[{"setting":"f2-c2000","run_id":"test-pf2-lrt-f2-c2000-201","fault_cleared_received":[1]},
                    {"setting":"off","run_id":"test-pf2-lrt-off-201","fault_cleared_received":[0]}]}])

    def test_lrt_pf2_group_counted_when_all_settings_are_exposed(self):
        records=[]
        for setting in ("off","f2-c2000"):
            rec=record(setting=setting,scenario="pf2",policy="lrt",seed=201,
                       events=[ev("fault_cleared",6,received=1,failed=1)])
            records.append(rec)
        summary=pb50.lrt_pf2_exposure_summary(records)
        self.assertEqual(summary,{"counted_seeds":1,"left_out_groups":[]})

    def test_lrt_pf1_left_out_group_does_not_contribute_to_F_and_reports_x1(self):
        records=[]
        for setting in ("off","f2-c2000"):
            for scenario in ("pf1","pf2"):
                for policy in pb50.POLICIES:
                    received=0 if setting=="off" and scenario=="pf1" and policy=="lrt" else 1
                    rec=record(setting=setting,scenario=scenario,policy=policy,seed=203,
                               events=[ev("fault_cleared",1,received=received,failed=1)])
                    rec["F"]={"rr":.1,"lr":.2,"lrt":.3}[policy]
                    records.append(rec)
        for setting in ("off","f2-c2000"):
            for scenario in pb50.BURSTS:
                for policy in ("rr","lr"):
                    records.append(record(setting=setting,scenario=scenario,policy=policy,seed=203,
                                          events=[ev("fault_cleared",1,received=1,failed=1),
                                                  ev("fault_cleared",31,received=1,failed=1)]))
        rows,_,_=pb50.score_values(records,"screening")
        self.assertAlmostEqual(rows["off"]["F"],.18)
        self.assertAlmostEqual(rows["f2-c2000"]["F"],.18)
        x1=[{"seed":203,"setting":"off","run_id":"pf1-lrt-off-x1","valid":True}]
        summary=pb50.lrt_pf1_exposure_summary(records,x1)
        self.assertEqual(summary["counted_seeds"],0)
        self.assertEqual(summary["left_out_groups"],[{"scenario":"pf1","policy":"lrt","seed":203,
            "runs":[{"setting":"f2-c2000","run_id":"test-pf1-lrt-f2-c2000-203","fault_cleared_received":[1]},
                    {"setting":"off","run_id":"test-pf1-lrt-off-203","fault_cleared_received":[0]}],
            "x1_runs_not_used":x1}])
        exposed_records=[record(setting=setting,scenario="pf1",policy="lrt",seed=204,
                                events=[ev("fault_cleared",1,received=1,failed=1)])
                         for setting in ("off","f2-c2000")]
        self.assertEqual(pb50.lrt_pf1_exposure_summary(exposed_records,[]),
                         {"counted_seeds":1,"left_out_groups":[]})

    def test_lrt_pf1_score_lists_left_out_group_and_unused_x1_in_json_and_markdown(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);results=root/"results/raw";results.mkdir(parents=True)
            planned=pb50.make_run("screening","pf1","lrt","off",203,1,2,prefix="pb50b")
            x1_id=pb50.run_id("screening","pf1","lrt","off",203,exposure="x1",prefix="pb50b")
            rows=[f"{planned['id']},1.0",f"{x1_id},1.0"]
            (root/"results/runs.csv").write_text("run_id,p95_ms\n"+"\n".join(rows)+"\n")
            x0_folder=results/planned["id"];x0_folder.mkdir();(x0_folder/"checks.json").write_text('{"run_valid":true}')
            x1_folder=results/x1_id;x1_folder.mkdir();(x1_folder/"checks.json").write_text('{"run_valid":true}')
            x0_events=[ev("fault_cleared",6,received=0,failed=0)]
            x1_events=[ev("probe_start",2),ev("probe_start",3)]
            def load_run(folder):
                return {"checks":{"run_valid":True},"env":{"git_commit":"commit-a"},
                        "events":x0_events if Path(folder).name==planned["id"] else x1_events,"summary":{}}
            fake_rows={"off":{"F":.1,"R":.2,"J":.3,"J_min":.3,"J_max":.3,
                              "J_by_repetition":[.3],"rejections":[]}}
            with patch.object(pb50,"plan",return_value=[planned]),patch.object(pb50,"load_run",side_effect=load_run), \
                 patch.object(pb50,"validate_run_env"),patch.object(pb50,"metrics_for",return_value={"F":.1,"p95":1.0}), \
                 patch.object(pb50,"score_values",return_value=(fake_rows,{},None)), \
                 patch.object(pb50,"choose",return_value={"choice":None,"reason":None,"advanced":[]}), \
                 patch.object(pb50,"report_run",side_effect=lambda rec:{"id":rec["run"]["id"]}):
                score=pb50.score_stage("screening",directory,"results/raw","pb50b")
            group=score["lrt_pf1_exposure"]["left_out_groups"][0]
            self.assertEqual(group["x1_runs_not_used"],[{"seed":203,"setting":"off","run_id":x1_id,"valid":True}])
            self.assertIn("X-3",[item["rule"] for item in score["settings"]["off"]["rejections"]])
            md=(results/"pb50b-screening-score.md").read_text()
            self.assertIn("PF1/lrt groups left out of F",md)
            self.assertIn("off=[0]",md)
            self.assertIn(x1_id+" (valid)",md)

    def test_exposure_repeats_run_before_next_scenario_seed_and_resume(self):
        with tempfile.TemporaryDirectory() as directory:
            first=pb50.make_run("screening","pf1","rr","off",101,1,1,prefix="ordering")
            second=pb50.make_run("screening","pf1","rr","f2-c2000",101,1,1,prefix="ordering")
            next_block=pb50.make_run("screening","pf2","lrt","off",101,1,1,prefix="ordering")
            commands=[first,second,next_block]
            executed=[]; events_by_id={}
            def fake_execute(command, env):
                executed.append(command["id"])
                folder=Path(env["root"])/env["results"]/command["id"]
                folder.mkdir(parents=True,exist_ok=True)
                (folder/"checks.json").write_text('{"run_valid":true}')
                received=0 if command["id"]==first["id"] else 1
                events_by_id[command["id"]]=[ev("fault_cleared",6,received=received,failed=1)]
                return 0
            with patch.object(pb50,"plan",return_value=commands), patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=fake_execute), patch.object(pb50,"load_run",side_effect=lambda folder:{"events":events_by_id[Path(folder).name]}):
                pb50.run_stage("screening",directory,"results/raw","ordering",None)
                repeated=[i for i,run_id in enumerate(executed) if "-x1" in run_id]
                next_original=executed.index(next_block["id"])
                self.assertTrue(repeated)
                self.assertLess(max(repeated),next_original)
                before_resume=list(executed)
                pb50.run_stage("screening",directory,"results/raw","ordering",None)
                self.assertEqual(executed,before_resume)

    def test_invalid_run_gets_one_valid_retry_and_invalid_pair_stops(self):
        with tempfile.TemporaryDirectory() as directory:
            run=pb50.make_run("screening","pf6","rr","off",101,1,1,prefix="retry")
            calls=[]
            def execute(command, env):
                calls.append(command["id"])
                folder=Path(env["root"])/env["results"]/command["id"]
                folder.mkdir(parents=True,exist_ok=True)
                (folder/"checks.json").write_text(json.dumps({"run_valid":"-r1-" in command["id"]}))
                return 0
            with patch.object(pb50,"plan",return_value=[run]), patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=execute), patch.object(pb50,"load_run",return_value={"events":[]}):
                pb50.run_stage("screening",directory,"results/raw","retry",None)
            self.assertEqual(calls,[run["id"],run["id"].replace("-r0-x0","-r1-x0")])

        with tempfile.TemporaryDirectory() as directory:
            run=pb50.make_run("screening","pf6","rr","off",101,1,1,prefix="stop")
            calls=[]
            def execute(command, env):
                calls.append(command["id"])
                folder=Path(env["root"])/env["results"]/command["id"]
                folder.mkdir(parents=True,exist_ok=True)
                (folder/"checks.json").write_text('{"run_valid":false}')
                return 0
            with patch.object(pb50,"plan",return_value=[run]), patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=execute):
                with self.assertRaisesRegex(RuntimeError,"invalid runs"):
                    pb50.run_stage("screening",directory,"results/raw","stop",None)
            self.assertEqual(len(calls),2)

    def test_partial_crash_folder_is_retried_without_overwriting_it(self):
        with tempfile.TemporaryDirectory() as directory:
            run=pb50.make_run("screening","pf6","rr","off",101,1,1,prefix="partial")
            root=Path(directory);results=root/"results/raw";partial=results/run["id"]
            partial.mkdir(parents=True)
            (partial/"env.json").write_text('{"keep":"original"}')
            calls=[]
            def execute(command, env):
                calls.append(command["id"])
                folder=Path(env["root"])/env["results"]/command["id"]
                folder.mkdir(parents=True,exist_ok=True)
                (folder/"checks.json").write_text('{"run_valid":true}')
                return 0
            with patch.object(pb50,"plan",return_value=[run]), patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=execute), patch.object(pb50,"load_run",return_value={"events":[]}):
                pb50.run_stage("screening",directory,"results/raw","partial",None)
            self.assertEqual(calls,[run["id"].replace("-r0-x0","-r1-x0")])
            self.assertEqual(json.loads((partial/"env.json").read_text()),{"keep":"original"})
            self.assertTrue(pb50.valid_folder(results/run["id"].replace("-r0-x0","-r1-x0")))

    def test_sigint_during_repeat_resumes_without_rerunning_valid_runs(self):
        with tempfile.TemporaryDirectory() as directory:
            first=pb50.make_run("screening","pf1","rr","off",101,1,1,prefix="signal")
            second=pb50.make_run("screening","pf1","rr","f2-c2000",101,1,1,prefix="signal")
            following=pb50.make_run("screening","pf2","lrt","off",101,1,1,prefix="signal")
            commands=[first,second,following]
            executed=[];events_by_id={}
            def make_valid(command,env,received):
                folder=Path(env["root"])/env["results"]/command["id"]
                folder.mkdir(parents=True,exist_ok=True)
                (folder/"checks.json").write_text('{"run_valid":true}')
                events_by_id[command["id"]]=[ev("fault_cleared",6,received=received,failed=1)]
            interrupted=[False]
            def execute(command,env):
                executed.append(command["id"])
                if "-x1" in command["id"] and not interrupted[0]:
                    interrupted[0]=True
                    folder=Path(env["root"])/env["results"]/command["id"]
                    folder.mkdir(parents=True,exist_ok=True)
                    (folder/"env.json").write_text('{"partial":true}')
                    raise KeyboardInterrupt
                make_valid(command,env,0 if command["id"]==first["id"] else 1)
                return 0
            loader=lambda folder:{"events":events_by_id[Path(folder).name]}
            with patch.object(pb50,"plan",return_value=commands), patch.object(pb50,"host_ready",return_value=(True,"ready")), \
                 patch.object(pb50,"execute",side_effect=execute), patch.object(pb50,"load_run",side_effect=loader):
                with self.assertRaises(KeyboardInterrupt):pb50.run_stage("screening",directory,"results/raw","signal",None)
                after_interrupt=list(executed)
                self.assertTrue(any("-x1" in run_id for run_id in after_interrupt))
                pb50.run_stage("screening",directory,"results/raw","signal",None)
            self.assertEqual(len(executed),len(set(executed)))
            self.assertEqual(executed[-1],commands[-1]["id"])
            self.assertLess(max(i for i,run_id in enumerate(executed) if "-x1" in run_id),
                            executed.index(commands[-1]["id"]))

    def test_pf5_report_uses_measured_count_and_unavailable_metrics(self):
        rec=record(scenario="pf5",events=[],p95=None)
        rec.update({"attempts":None,"successes":None,"F":None})
        rec["run"].update({"o":1,"u":2})
        rec["data"]={"summary":{"metrics":{"iterations":{"count":999},
            "http_reqs{scenario:measure}":{"count":12}}}}
        full_report=pb50.report_run(rec)
        report=full_report["pf5"]
        self.assertEqual(report["completed_iterations"],12)
        self.assertEqual(report["dropped"],"unavailable")
        self.assertEqual(report["scheduled_attempts_plus_dropped"],"unavailable")
        self.assertEqual((full_report["attempts"],full_report["successes"],full_report["F"]),
                         ("unavailable","unavailable","unavailable"))


class PB50ScoreTests(unittest.TestCase):
    def test_pf5_lrt_partial_x1_scores_first_x0_and_reports_x1_rejection(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);results=root/"results/raw";results.mkdir(parents=True)
            (results/"pb50b-screening-score.json").write_text('{"advanced":["f2-c2000","f3-c5000","f5-c2000","f5-c5000"]}')
            settings=("off","f2-c2000","f3-c5000","f5-c2000","f5-c5000")
            planned=[pb50.make_run("selection","pf5","lrt",setting,201,1,2,prefix="pb50b") for setting in settings]
            paths={};rows=[];events_by_id={}
            for run in planned:
                first=run["id"]
                ids=[first]
                if run["setting"]=="f5-c5000":
                    invalid=results/first;invalid.mkdir();(invalid/"checks.json").write_text('{"run_valid":false}')
                    retry=pb50.run_id("selection","pf5","lrt",run["setting"],201,retry="r1",prefix="pb50b")
                    ids=[first,retry]
                else:
                    retry=first
                    folder=results/first;folder.mkdir();(folder/"checks.json").write_text('{"run_valid":true}')
                folder=results/retry
                if retry!=first:
                    folder.mkdir();(folder/"checks.json").write_text('{"run_valid":true}')
                events_by_id[retry]=[ev("fault_cleared",6,received=0 if run["setting"]=="f5-c5000" else 1),
                                     ev("fault_cleared",16,received=1),ev("fault_cleared",26,received=1)]
                paths[retry]=folder
                for run_id in ids:
                    rows.append(f"{run_id},1.0")
            x1_ids=[]
            for setting in settings[:3]:
                for retry in ("r0","r1"):
                    run_id=pb50.run_id("selection","pf5","lrt",setting,201,retry=retry,exposure="x1",prefix="pb50b")
                    folder=results/run_id;folder.mkdir()
                    is_valid=retry=="r1"
                    (folder/"checks.json").write_text('{"run_valid":true}' if is_valid else '{"run_valid":false}')
                    if is_valid:
                        rows.append(f"{run_id},1.0")
                        events=[ev("probe_start",2),ev("probe_start",3)] if setting=="off" else []
                        events_by_id[run_id]=events;paths[run_id]=folder
                    x1_ids.append((run_id,is_valid))
            run_id=pb50.run_id("selection","pf5","lrt",settings[3],201,exposure="x1",prefix="pb50b")
            folder=results/run_id;folder.mkdir();(folder/"checks.json").write_text('{"run_valid":true}')
            rows.append(f"{run_id},1.0");events_by_id[run_id]=[];paths[run_id]=folder;x1_ids.append((run_id,True))
            (root/"results/runs.csv").write_text("run_id,p95_ms\n"+"\n".join(rows)+"\n")
            def load_run(folder):
                run_id=Path(folder).name
                return {"checks":{"run_valid":True},"env":{"git_commit":"commit-a"},"events":events_by_id[run_id],"summary":{}}
            fake_rows={setting:{"F":.1,"R":.2,"J":.3,"J_min":.3,"J_max":.3,
                                "J_by_repetition":[.3],"rejections":[]} for setting in settings}
            with patch.object(pb50,"plan",return_value=planned),patch.object(pb50,"load_run",side_effect=load_run), \
                 patch.object(pb50,"validate_run_env"),patch.object(pb50,"metrics_for",side_effect=lambda run,data,row:{"F":.1,"p95":1.0}), \
                 patch.object(pb50,"score_values",return_value=(fake_rows,{},None)), \
                 patch.object(pb50,"choose",return_value={"choice":None,"reason":None,"advanced":[]}), \
                 patch.object(pb50,"report_run",side_effect=lambda rec:{"id":rec["run"]["id"]}):
                score=pb50.score_stage("selection",directory,"results/raw","pb50b")
            self.assertEqual([run["id"] for run in score["runs"]],[run["id"] for run in planned[:-1]]+
                             [pb50.run_id("selection","pf5","lrt","f5-c5000",201,retry="r1",prefix="pb50b")])
            group=score["lrt_pf5_exposure"]["left_out_groups"][0]
            counts={run["setting"]:run["fault_cleared_received"] for run in group["runs"]}
            expected_counts={run["setting"]:[event.get("received") for event in events_by_id[
                pb50.run_id("selection","pf5","lrt",run["setting"],201,retry="r1",prefix="pb50b")
                if run["setting"]=="f5-c5000" else run["id"]]] for run in planned}
            self.assertEqual(counts,expected_counts)
            self.assertEqual([(run["run_id"],run["valid"]) for run in group["x1_runs_not_used"]],x1_ids)
            self.assertIn("X-3",[item["rule"] for item in score["settings"]["off"]["rejections"]])
            md=(results/"pb50b-selection-score.md").read_text()
            self.assertIn("PF5/lrt groups with insufficient exposure, scored from x0",md)
            self.assertIn("off=[1, 1, 1]",md)
            self.assertIn(x1_ids[0][0]+" (invalid)",md)

    def test_summary_counts(self):
        run={"setting":"f2-c2000"}
        data={"events":[],"summary":{"metrics":{"http_reqs{scenario:measure}":{"count":12},
            "measured_successful_requests":{"count":10},"measured_success_duration":{"values":{"p(95)":.5}}}}}
        row={"p95_ms":.5}
        got=pb50.metrics_for(run,data,row)
        self.assertEqual((got["attempts"],got["successes"]),(12,10))
        self.assertAlmostEqual(got["F"],1/6)

    def test_F_and_R(self):
        records=[]
        for scenario in ("pf1","pf2"):
            for policy in pb50.POLICIES:
                events=[ev("readiness_changed",0,ready=True),ev("fault_cleared",5,received=1,failed=1)]
                if scenario=="pf2":events.extend([ev("ejected",6),ev("closed",11)])
                records.append(record(scenario=scenario,policy=policy,events=events))
        for scenario in pb50.BURSTS:
            for policy in ("rr","lr"):
                records.append(record(scenario=scenario,policy=policy,events=[ev("readiness_changed",0,ready=True),
                    ev("fault_cleared",5,received=1,failed=1),ev("ejected",6),ev("closed",11),
                    ev("fault_cleared",31,received=1,failed=1),ev("ejected",32),ev("closed",37)]))
        rows,_,_=pb50.score_values(records,"screening")
        self.assertAlmostEqual(rows["f2-c2000"]["F"],.01)
        self.assertAlmostEqual(rows["f2-c2000"]["R"],.25)

    def test_X1_X2_X3_X4(self):
        cases=[record(scenario="pf6",events=[ev("ejected",2)]),
               record(scenario="pf3a",events=[ev("fault_injected",1),ev("ejected",2),ev("fault_cleared",3,failed=1,received=1)]),
               record(scenario="pf6",events=[ev("ejected",1),ev("ejected",2,backend="worker2")]),
               record(scenario="pf2",events=[ev("fault_cleared",1),ev("ejected",2)])]
        rej,_=pb50.rejected_settings(cases,"screening")
        self.assertEqual({r["rule"] for r in rej["f2-c2000"]},{"X-1","X-2","X-3","X-4"})

    def test_X3_rejects_overlapping_designated_probes(self):
        events=[ev("probe_start",1),ev("probe_start",2),ev("probe_result",3)]
        rejected,_=pb50.rejected_settings([record(events=events)],"screening")
        self.assertIn("X-3",[item["rule"] for item in rejected["f2-c2000"]])

    def test_X5_and_AA_stop(self):
        records=[]
        for seed in range(201,206):
            for policy in pb50.POLICIES:
                records.extend([record(setting="off",scenario="pf6",policy=policy,seed=seed,p95=10),
                                record(setting="f2-c2000",scenario="pf6",policy=policy,seed=seed,p95=11),
                                record(setting="off",scenario="pf6",policy=policy,seed=seed,p95=10.2,aa=True),
                                record(setting="f2-c2000",scenario="pf6",policy=policy,seed=seed,p95=10.3,aa=True)])
        rej,reason=pb50.rejected_settings(records,"selection")
        self.assertIn("X-5",[x["rule"] for x in rej["f2-c2000"]]);self.assertIsNone(reason)
        records[-1]["p95"]=11
        _,reason=pb50.rejected_settings(records,"selection")
        self.assertIn("A/A",reason)

    def test_X5_uses_per_seed_tolerance_and_policy_median(self):
        cases=[
            ("rr median positive after per-seed tolerance",[.11,.12,.12,.13,.13],"rr",True),
            ("rr median at zero after per-seed tolerance",[.09,.115,.09,.125,.12],"rr",False),
            ("lr median is checked separately",[.11,.12,.12,.13,.13],"lr",True),
        ]
        for name,differences,trigger_policy,reject in cases:
            with self.subTest(name=name):
                records=[]
                for index,seed in enumerate(range(201,206)):
                    for policy in pb50.POLICIES:
                        base=2.0 + index * .1
                        delta=differences[index] if policy==trigger_policy else .09
                        records.extend([
                            record(setting="off",policy=policy,seed=seed,p95=base),
                            record(setting="f2-c2000",policy=policy,seed=seed,p95=base+delta),
                            record(setting="off",policy=policy,seed=seed,p95=base+.01,aa=True),
                            record(setting="f2-c2000",policy=policy,seed=seed,p95=base+.01,aa=True),
                        ])
                rejected,_=pb50.rejected_settings(records,"selection")
                self.assertEqual("X-5" in [item["rule"] for item in rejected["f2-c2000"]],reject)

    def test_pareto_and_screening_cut(self):
        rows={"f2-c2000":{"F":0.,"R":0.,"J":0},"f3-c2000":{"F":1.,"R":1.,"J":1},
              "f5-c2000":{"F":.1,"R":.1,"J":2},"f2-c5000":{"F":.2,"R":.2,"J":3},"f3-c5000":{"F":.3,"R":.3,"J":4}}
        self.assertEqual(pb50.pareto(rows,{}),["f2-c2000"])
        rows={s:{**rows[s],"F":float(i),"R":float(5-i),"J":float(i)} for i,s in enumerate(rows)}
        self.assertEqual(len(pb50.choose("screening",rows,{},None)["advanced"]),4)

    def test_tie_and_inconsistency(self):
        tied={"f2-c2000":{"F":0,"R":0,"J":1,"J_by_repetition":[1,1,1]},
              "f3-c2000":{"F":0,"R":0,"J":1.1,"J_by_repetition":[1.1,1.1,1.1]}}
        self.assertEqual(pb50.choose("selection",tied,{},None)["choice"],"f3-c2000")
        bad={"f2-c2000":{"F":0,"R":0,"J":1,"J_by_repetition":[1,1,1,10,10]},
             "f3-c2000":{"F":0,"R":0,"J":2,"J_by_repetition":[0,0,100,100,100]}}
        self.assertIsNone(pb50.choose("selection",bad,{},None)["choice"])
        self.assertIn("inconsistent",pb50.choose("selection",bad,{},None)["reason"])

    def test_host_probe_and_pilot_command_seams(self):
        with tempfile.TemporaryDirectory() as d:
            script=Path(d,"probe");script.write_text('#!/bin/sh\nprintf \'{"ac_power":true,"load1":1}\'\n');script.chmod(0o755)
            with patch.dict(os.environ,{"HOST_PROBE":str(script)}):self.assertTrue(pb50.host_ready()[0])
            pilot=Path(d,"pilot");pilot.write_text("#!/bin/sh\ntest \"$RATE\" = 2050 && test \"$MIN_SUCCESS\" = 0\n");pilot.chmod(0o755)
            run=pb50.make_run("screening","pf1","rr","f2-c2000",101,1,1,prefix="smoke")
            with patch.dict(os.environ,{"PILOT_COMMAND":str(pilot)}):
                self.assertEqual(pb50.execute(run,{"root":d,"results":"results/raw"}),0)

    def test_events_jsonl_fixture_reader(self):
        with tempfile.TemporaryDirectory() as d:
            folder=Path(d)
            (folder/"env.json").write_text('{}')
            (folder/"checks.json").write_text('{}')
            (folder/"summary.json").write_text('{}')
            event=ev("ejected",1); blocked=ev("ejection_blocked",2)
            (folder/"events.jsonl").write_text(json.dumps(event)+"\n"+json.dumps(blocked)+"\n")
            loaded=pb50.load_run(folder)
            self.assertEqual(loaded["events"],[event])
            self.assertEqual(loaded["ejection_blocked_count"],1)

    def test_score_env_mismatch_names_run_and_setting(self):
        planned = pb50.make_run("screening", "pf1", "rr", "off", 101, 1, 2)
        load = {"policy":"rr", "seed":101, "faults":planned["faults"],
                "proxy_config":planned["settings_config"], "worker_config":planned["worker_config"],
                "rate_per_s":2050, "warmup":"30s", "duration":"70s", "vus":50,
                "min_success":planned["min_success"], "mix":"light"}
        pb50.validate_run_env(planned, {"load":load})
        for key, value in (("rate_per_s", 2049), ("faults", "worker2:start:end"),
                           ("worker_config", "config/worker.json")):
            with self.subTest(key=key):
                load[key] = value
                with self.assertRaisesRegex(ValueError, planned["id"]):
                    pb50.validate_run_env(planned, {"load":load})
                load[key] = {"rate_per_s":2050, "faults":planned["faults"],
                             "worker_config":planned["worker_config"]}[key]

    def test_score_stage_rejects_fault_and_worker_config_mismatches(self):
        planned = pb50.make_run("screening", "pf1", "rr", "off", 101, 1, 2, prefix="stub")
        expected_load = {"policy":"rr", "seed":101, "faults":planned["faults"],
                         "proxy_config":planned["settings_config"], "worker_config":planned["worker_config"],
                         "rate_per_s":2050, "warmup":"30s", "duration":"70s", "vus":50,
                         "min_success":planned["min_success"], "mix":"light"}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            results = root / "results/raw"
            results.mkdir(parents=True)
            (root / "results/runs.csv").write_text(f"run_id,p95_ms\n{planned['id']},1.0\n")
            folder = results / planned["id"]
            folder.mkdir()
            (folder / "checks.json").write_text('{"run_valid":true}')
            for key, value in (("faults", "worker2:start:end"),
                               ("worker_config", "config/worker.json")):
                with self.subTest(key=key):
                    load = dict(expected_load, **{key:value})
                    stub = {"env":{"load":load}, "checks":{"run_valid":True},
                            "summary":{}, "events":[], "ejection_blocked_count":0}
                    with patch.object(pb50, "plan", return_value=[planned]), \
                         patch.object(pb50, "load_run", return_value=stub):
                        with self.assertRaisesRegex(ValueError, f"{planned['id']} env.json load mismatch:.*{key}"):
                            pb50.score_stage("screening", directory, "results/raw", "stub")

    def test_score_provenance_lists_commits_and_hashes_by_setting(self):
        records = [
            {"run":{"setting":"off"},"data":{"env":{"git_commit":"abc","config_hash":"h1"}}},
            {"run":{"setting":"off"},"data":{"env":{"git_commit":"def","config_hash":"h2"}}},
            {"run":{"setting":"f2-c2000"},"data":{"env":{"git_commit":"abc","config_hash":"h1"}}},
        ]
        provenance = pb50.score_provenance(records)
        self.assertEqual(provenance, {"git_commits":["abc","def"],
            "config_hashes_by_setting":{"f2-c2000":["h1"],"off":["h1","h2"]}})
        self.assertEqual(pb50.provenance_warning(provenance["git_commits"]),
                         "Warning: selected runs contain multiple git_commit values: abc, def")


if __name__=="__main__":unittest.main()
