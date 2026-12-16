"""Adversarial tests for the PB-25 run driver (EV-229; AC-28, NFR-01, NFR-02, NFR-04, NFR-05).

One test per claim of the must-be-proven list; the claim number is in the test name (test_cNN_...).
A claim found false was marked "BROKEN" and expectedFailure until pb25.py was fixed (docstrings say "(fixed)").

Nothing here starts pilot.sh, k6, Docker or the owner's lab lock. Pilots, docker and the host probe are
fakes. Campaigns that take the lock run a copy of the driver in a temporary repository under a
temporary HOME.
"""
import contextlib
import io
import itertools
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import subprocess
import sys
import time
import unittest
from unittest.mock import patch

import pb24
import pb25
import test_pb25
from test_pb24 import HEADER

REPO = pb25.ROOT
# What the driver needs to run as a script, copied into a temporary repository.
TREE = [f"experiments/analysis/{name}.py" for name in ("pb25", "pb24", "pb50", "lablock", "runs")] + [
    "experiments/lab-lock.sh", "go.mod", "go.sum", "cmd/lablock", "internal/lablock"]
GO_ENV = {}
DOCKER_PATIENCE = 15  # seconds a `docker info` may take before the campaign must have given up on it

# Stands in for experiments/pilot.sh around test_pb25.FAKE_PILOT. HOOK is a JSON list of
# {"match": run name, "pre": [[op, arg]], "post": [[op, arg]], "status": int}.
WRAPPER = """
import fcntl, json, os, runpy, signal, subprocess, sys, time
from pathlib import Path

def stop(signum, frame):
    time.sleep(0.5)  # like pilot.sh, finish the record before exiting
    Path("cleaned.txt").write_text("done")
    sys.exit(128 + signum)

for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
    signal.signal(signum, stop)
name = sys.argv[1]
hooks = [hook for hook in json.loads(os.environ.get("HOOK") or "[]") if hook["match"] == name]

def lock_state():
    try:
        os.fstat(9)
    except OSError:
        return False, False
    probe = os.open(Path.home() / ".cloudadapt" / "lab.lock", os.O_RDWR)
    try:
        fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        return True, True
    finally:
        os.close(probe)
    return True, False

def act(op, arg=None):
    if op == "exit":
        sys.exit(arg)
    elif op == "kill":
        os.kill(os.getppid(), getattr(signal, arg))
        time.sleep(30)
    elif op == "wait":
        parent = os.getppid()
        for _ in range(1200):
            if Path(arg).exists() or os.getppid() != parent:
                break
            time.sleep(0.05)
    elif op == "invalid":
        os.environ["FAKE_INVALID"] = name
    elif op == "commit":
        subprocess.run(["git", "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
                        "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "x"], check=True)
    elif op == "touch":
        Path(arg).parent.mkdir(parents=True, exist_ok=True)
        Path(arg).touch()
    elif op == "write":
        (Path(os.environ["RESULTS"]) / name / arg[0]).write_text(arg[1])

fd9, locked = lock_state()
with open("started.txt", "a") as log:
    log.write(json.dumps({"name": name, "fd9": fd9, "locked": locked}) + "\\n")
for hook in hooks:
    for step in hook.get("pre", ()):
        act(*step)
status = 0
try:
    runpy.run_path(str(Path(__file__).with_name("pilot.py")), run_name="__main__")
except SystemExit as stopped:
    status = stopped.code or 0
for hook in hooks:
    for step in hook.get("post", ()):
        act(*step)
    if hook.get("status") is not None:
        status = hook["status"]
sys.exit(status)
"""

# Every variable the run path reads that the driver does not set, and why a stale value is harmless.
REVIEWED = {
    "CLOUDADAPT_PILOT_RESULTS_DIR": "pilot.sh exports it itself before compose runs",
    "CLOUDADAPT_PILOT_PROXY_CONFIG": "pilot.sh exports it itself before compose runs",
    "CLOUDADAPT_PILOT_WORKER_CONFIG": "pilot.sh exports it itself before compose runs",
    "CLOUDADAPT_PILOT_PID": "pilot.sh unsets it for the phases process when FAULTS is empty",
    "CLOUDADAPT_LAB_LOCK_PID": "used only when equal to the reader's own PID and the kernel lock agrees",
    "HIGH_RATE": "pilot.sh refuses it unless SCENARIO is E03, which pb25.py never sets (PB-26)",
    "HOME": "holds the lock path; a different HOME means a different lock (not checked)",
    "DOCKER_HOST": "the driver's docker info and pilot.sh see the same engine; env.json records docker",
    "DOCKER_CONTEXT": "the driver's docker info and pilot.sh see the same engine; env.json records docker",
}
# Not reviewed but refused (pb25.INHERITED and BASH_FUNC_*): bash reads them before pilot.sh's first line or on every
# command, so they can rewrite any run variable, shadow docker, curl or sleep, or run the lab under emulation that
# env.json does not record. PB25_TEST_FAKES does not allow them.


def setUpModule():
    cache, modules, path = subprocess.check_output(["go", "env", "GOCACHE", "GOMODCACHE", "GOPATH"], text=True).split("\n")[:3]
    GO_ENV.update(GOCACHE=cache, GOMODCACHE=modules, GOPATH=path, GOTOOLCHAIN="local")


def plan_names(block=4):
    return [name for name, _ in pb25.plan("demo", [block])]


def hook(name, *, pre=(), post=(), status=None):
    return {"match": name, "pre": list(pre), "post": list(post), "status": status}


class PB25Adversarial(unittest.TestCase):
    fake_docker = test_pb25.PB25Tests.fake_docker
    calls = test_pb25.PB25Tests.calls

    def setUp(self):
        test_pb25.PB25Tests.setUp(self)  # temporary repo, fake pilot, fake docker, host probe
        self.base = self.docker.parent
        self.home = self.base / "home"
        self.home.mkdir()
        self.go = self.base / "go"  # creating it releases a blocked fake
        self.addCleanup(self.go.touch)
        (self.base / "wrapper.py").write_text(WRAPPER)
        environment = patch.dict(os.environ, PILOT_COMMAND=shlex.join([sys.executable, str(self.base / "wrapper.py")]))
        environment.start()
        self.addCleanup(environment.stop)

    def hooks(self, *hooks):
        return {"HOOK": json.dumps(hooks)}

    def docker_stub(self, body):
        count = self.base / "docker.count"
        self.docker.write_text(f"#!/bin/sh\nn=$(( $(cat '{count}' 2>/dev/null || echo 0) + 1 ))\necho $n > '{count}'\n{body}\n")
        self.docker.chmod(0o755)

    def run_main(self, *argv, env=None):
        stderr = io.StringIO()
        try:
            with contextlib.redirect_stderr(stderr), patch.dict(os.environ, env or {}):
                status = pb25.main(["run", "demo", *argv], root=self.root)
        except SystemExit as stopped:
            status = stopped.code
        return status, stderr.getvalue()

    def started(self):
        log = self.root / "started.txt"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def started_names(self):
        return [run["name"] for run in self.started()]

    def install_tree(self):
        for path in TREE:
            source, target = REPO / path, self.root / path
            target.parent.mkdir(parents=True, exist_ok=True)
            if source.is_dir():
                shutil.copytree(source, target, ignore=shutil.ignore_patterns("*_test.go"))
            else:
                shutil.copy2(source, target)
        git = ["git", "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
               "-c", "core.hooksPath=/dev/null"]
        subprocess.run(["git", "add", "-A"], cwd=self.root, check=True)
        subprocess.run([*git, "commit", "-qm", "tree"], cwd=self.root, check=True)

    def spawn(self, *argv, env=None):
        """Run the copied driver as `python pb25.py run demo ...` in its own session; HOME is temporary."""
        environment = dict(os.environ, HOME=str(self.home), PYTHONDONTWRITEBYTECODE="1", **GO_ENV, **(env or {}))
        proc = subprocess.Popen(
            [sys.executable, str(self.root / "experiments/analysis/pb25.py"), "run", "demo", *argv], cwd=self.root,
            env=environment, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, start_new_session=True)
        self.addCleanup(self.reap, proc)
        return proc

    def reap(self, proc):
        if proc.poll() is None:
            with contextlib.suppress(ProcessLookupError, PermissionError):
                os.killpg(proc.pid, signal.SIGKILL)
            proc.wait()
        for pipe in (proc.stdout, proc.stderr):
            pipe.close()

    def finish(self, proc, timeout=90):
        try:
            out, err = proc.communicate(timeout=timeout)
        except subprocess.TimeoutExpired:
            self.fail("the campaign did not finish")
        return proc.returncode, out, err

    def wait_for(self, condition, what, timeout=60):
        deadline = time.monotonic() + timeout
        while not condition():
            self.assertLess(time.monotonic(), deadline, f"timed out waiting for {what}")
            time.sleep(0.05)

    # Claim 1: no evaluation run with settings other than the plan.

    def test_c01_stale_values_for_every_planned_setting_do_not_reach_the_pilot(self):
        """Claim 1: the driver sets all 16 pilot_env keys, so an exported junk value never gets through."""
        keys = pb24.pilot_env("x", 1, 1, "light", "pool", "none", 1, "c")
        self.assertEqual(self.run_main("--block", "4", env=dict.fromkeys(keys, "junk"))[0], 0)
        planned = pb25.plan("demo", [4])
        self.assertEqual(len(self.calls()), len(planned))
        for (_, seen), (_, env) in zip(self.calls(), planned):
            self.assertEqual({key: seen[key] for key in env}, env)

    def test_c01_every_other_variable_the_run_path_reads_is_reviewed(self):
        """Claim 1: tripwire. pilot.sh, lab-lock.sh, compose, k6 and runrecord read only the planned keys plus REVIEWED."""
        read = lambda path: (REPO / path).read_text()
        pilot, lock, compose = read("experiments/pilot.sh"), read("experiments/lab-lock.sh"), read("deploy/compose.yaml")
        go = "".join(path.read_text() for folder in ("cmd/runrecord", "internal/runrecord")
                     for path in (REPO / folder).glob("*.go") if not path.name.endswith("_test.go"))
        names = set(re.findall(r"\$\{([A-Z][A-Z0-9_]*)(?:-|:-|:\?)", pilot + lock + compose))
        names |= set(re.findall(r'Getenv\("([A-Z][A-Z0-9_]*)"\)', go))
        # k6 sees only what pilot.sh passes with -e.
        self.assertLessEqual(set(re.findall(r"__ENV\.([A-Z][A-Z0-9_]*)", read("experiments/k6/pilot.js"))),
                             set(re.findall(r'-e "([A-Z][A-Z0-9_]*)=', pilot)))
        planned = set(pb25.plan("demo")[0][1])
        self.assertLessEqual(planned, set(pb24.pilot_env("x", 1, 1, "light", "pool", "none", 1, "c")) | {"SCENARIO", "RESULTS"})
        self.assertEqual(names - planned, set(REVIEWED))
        for needle in ("export CLOUDADAPT_PILOT_RESULTS_DIR=", "export CLOUDADAPT_PILOT_PROXY_CONFIG=$PROXY_CONFIG",
                       "CLOUDADAPT_PILOT_WORKER_CONFIG=$WORKER_CONFIG", "unset CLOUDADAPT_PILOT_PID"):
            self.assertIn(needle, pilot)
        self.assertIn('!= str(os.getpid())', read("experiments/analysis/lablock.py"))

    def test_c01_exported_pilot_command_is_refused_or_named(self):
        """Claim 1 (fixed): PILOT_COMMAND exported in a real campaign silently replaces experiments/pilot.sh."""
        status, message = self.run_main("--block", "4", env={pb25.FAKES: ""})  # setUp exports PILOT_COMMAND
        self.assertTrue("PILOT_COMMAND" in message or (status != 0 and not self.started()),
                        f"campaign ran {len(self.started())} runs through PILOT_COMMAND, status {status}, stderr {message!r}")

    def test_c01_exported_host_probe_is_refused_or_named(self):
        """Claim 1 (fixed): HOST_PROBE exported in a real campaign silently replaces the AC-power and load check."""
        status, message = self.run_main("--block", "4", env={pb25.FAKES: ""})  # setUp exports HOST_PROBE
        self.assertTrue("HOST_PROBE" in message or (status != 0 and not self.started()),
                        f"campaign ran {len(self.started())} runs on HOST_PROBE, status {status}, stderr {message!r}")

    def test_c01_exported_shell_and_docker_variables_are_refused(self):
        """Claim 1 (fixed): each family that changes how bash runs pilot.sh is refused by name, even with the fakes switch."""
        for name in (*pb25.INHERITED, "BASH_FUNC_docker%%"):
            with self.subTest(name=name):
                status, message = self.run_main("--block", "4", env={name: "x"})  # setUp sets PB25_TEST_FAKES=1
                self.assertEqual((status, self.started()), (1, []))
                self.assertIn(name, message)

    # Claim 2: an existing name stops the campaign before the first run.

    def refused(self, name, *argv):
        status, message = self.run_main(*argv)
        self.assertEqual((status, self.started()), (1, []), f"{name} {argv}")
        return message

    def test_c02_existing_folder_or_csv_row_refuses_every_planned_name(self):
        """Claim 2: for each of the 98 names, a results/raw folder or a runs.csv row refuses, in full and with --block."""
        raw, csv = self.root / "results/raw", self.root / "results/runs.csv"
        for name in (name for name, _ in pb25.plan("demo")):
            block = name.rsplit("-b", 1)[1]
            row = dict.fromkeys(HEADER, "not_applicable")
            row["run_id"] = name
            for form in ("folder", "csv"):
                if form == "folder":
                    (raw / name).mkdir(parents=True)
                else:
                    csv.write_text(f"{','.join(HEADER)}\n{','.join(row.values())}\n")
                for argv in ((), ("--block", block)):
                    with self.subTest(name=name, form=form, argv=argv):
                        self.assertIn(f"refusing existing run {name}", self.refused(name, *argv))
                if form == "folder":
                    (raw / name).rmdir()
                else:
                    csv.unlink()

    def test_c02_existing_driver_log_refuses_every_planned_name(self):
        """Claim 2 (fixed): <name>.driver.log in results/raw is not refused (existing_run compares whole entry names)."""
        raw = self.root / "results/raw"
        raw.mkdir(parents=True)
        for name in (name for name, _ in pb25.plan("demo", [4])):
            (raw / f"{name}.driver.log").touch()
            self.refused(name, "--block", "4")
            (raw / f"{name}.driver.log").unlink()

    # Claim 3: the Docker check is made before every run.

    def test_c03_docker_numbers_changing_mid_campaign_stop_before_the_next_run(self):
        """Claim 3: the check runs before each run, not once; after the third run it stops, with a message."""
        self.docker_stub(f"if [ $n -le 3 ]; then echo '{pb25.DOCKER}'; else echo '6 4108865536'; fi")
        status, message = self.run_main("--block", "4")
        names = plan_names()
        self.assertEqual((status, self.started_names()), (1, names[:3]))
        self.assertIn(f"stopped before {names[3]}", message)
        self.assertIn("6 4108865536", message)

    def test_c03_missing_docker_stops_cleanly(self):
        """Claim 3: no docker on PATH is a one-line message and no run, not a traceback."""
        git = self.base / "gitonly"
        git.mkdir()
        (git / "git").symlink_to(shutil.which("git"))
        with patch.dict(os.environ, PATH=str(git)):
            status, message = self.run_main("--block", "4")
        self.assertEqual((status, self.started()), (1, []))
        self.assertIn("docker", message.lower())
        self.assertNotIn("Traceback", message)

    def test_c03_failing_docker_stops_cleanly(self):
        """Claim 3: docker info exiting 1 is a one-line message and no run."""
        self.docker_stub("exit 1")
        status, message = self.run_main("--block", "4")
        self.assertEqual((status, self.started()), (1, []))
        self.assertIn("docker", message.lower())
        self.assertNotIn("Traceback", message)

    def test_c03_hanging_docker_stops_the_campaign(self):
        """Claim 3 (fixed): `docker info` has no timeout, so a hung Docker hangs the campaign forever."""
        called = self.base / "docker.called"
        self.docker_stub(f"touch '{called}'; exec sleep 600")
        self.install_tree()
        proc = self.spawn("--block", "4")
        self.wait_for(called.exists, "the docker check")
        try:
            proc.communicate(timeout=DOCKER_PATIENCE)
        except subprocess.TimeoutExpired:
            self.fail(f"{DOCKER_PATIENCE} s after docker info hung, the campaign is still waiting")
        self.assertEqual((proc.returncode, self.started()), (1, []))

    def test_c03_docker_is_checked_again_after_the_host_wait(self):
        """Claim 3 (fixed): the check comes before wait_for_host, so Docker can change while the run waits for AC power."""
        waited = self.base / "waited"
        probe = (f"import json, pathlib\nwaited = pathlib.Path({str(waited)!r})\n"
                 f"if waited.exists():\n    print(json.dumps({{'ac_power': True, 'load1': 0}}))\nelse:\n    waited.touch()\n"
                 f"    pathlib.Path({str(self.docker)!r}).write_text(\"#!/bin/sh\\necho '6 4108865536'\\n\")\n"
                 f"    print(json.dumps({{'ac_power': False, 'load1': 0}}))\n")
        with patch.dict(os.environ, HOST_PROBE=shlex.join([sys.executable, "-c", probe])), \
                patch.object(pb24.time, "sleep"), contextlib.redirect_stdout(io.StringIO()):
            self.run_main("--block", "4")
        self.assertEqual(self.started_names(), [], "the first run started on a Docker that no longer matches")

    # Claim 4: no record stops, invalid record is kept, the end-of-campaign list is always printed.

    def test_c04_no_record_stops_and_earlier_invalid_runs_are_still_listed(self):
        """Claim 4: a pilot that exits 0 or 1 without a record stops the campaign; run 1's invalid line is still printed."""
        names = plan_names()
        for code in (0, 1):
            with self.subTest(exit=code):
                shutil.rmtree(self.root / "results", ignore_errors=True)
                (self.root / "started.txt").unlink(missing_ok=True)
                status, message = self.run_main("--block", "4", env=self.hooks(
                    hook(names[0], pre=[["invalid"]]), hook(names[2], pre=[["exit", code]])))
                self.assertEqual((status, self.started_names()), (1, names[:3]))
                self.assertIn("expected one CSV row, found 0", message)
                self.assertIn(f"invalid runs:\n{names[0]}: k6 exit code 99", message)

    def test_c04_valid_record_with_a_failed_exit_stops(self):
        """Claim 4: a valid record but pilot exit 1 is a disagreement and stops the campaign."""
        names = plan_names()
        status, message = self.run_main("--block", "4", env=self.hooks(hook(names[1], status=1)))
        self.assertEqual((status, self.started_names()), (1, names[:2]))
        self.assertIn("despite a valid record", message)

    def test_c04_invalid_record_with_exit_0_stops(self):
        """Claim 4 (fixed): an invalid record with pilot exit 0 is accepted as an ordinary invalid run (pilot.sh cannot do that)."""
        names = plan_names()
        status, message = self.run_main("--block", "4", env=self.hooks(hook(names[1], pre=[["invalid"]], status=0)))
        self.assertEqual(self.started_names(), names[:2], f"campaign went on through {len(self.started())} runs")

    def test_c04_invalid_records_are_kept_and_the_campaign_goes_on(self):
        """Claim 4: invalid runs 2 and 5 are kept; all 7 run, both are listed in order, exit 1."""
        names = plan_names()
        status, message = self.run_main("--block", "4", env=self.hooks(
            hook(names[1], pre=[["invalid"]], status=1), hook(names[4], pre=[["invalid"]], status=1)))
        self.assertEqual((status, self.started_names()), (1, names))
        self.assertIn(f"invalid runs:\n{names[1]}: k6 exit code 99\n{names[4]}: k6 exit code 99\n", message + "\n")
        self.assertEqual(len(re.findall(r"k6 exit code 99", message)), 2)

    def corrupt_record(self, file, text):
        """Run block 4 with run 1's record file replaced by text; a raised error is a traceback for the owner."""
        names = plan_names()
        shutil.rmtree(self.root / "results", ignore_errors=True)
        (self.root / "started.txt").unlink(missing_ok=True)
        try:
            status, _ = self.run_main("--block", "4", env=self.hooks(hook(names[0], post=[["write", [file, text]]])))
        except Exception as error:  # noqa: BLE001
            self.fail(f"traceback: {type(error).__name__}: {error}")
        self.assertEqual((status, self.started_names()), (1, names[:1]))

    def test_c04_empty_or_truncated_record_stops_with_a_message(self):
        """Claim 4: env.json or checks.json that is {} or cut off stops the campaign with a message."""
        for file, text in itertools.product(("env.json", "checks.json"), ("{}", "{")):
            with self.subTest(file=file, text=text):
                self.corrupt_record(file, text)

    def test_c04_record_that_is_not_a_json_object_stops_with_a_message(self):
        """Claim 4 (fixed): env.json or checks.json holding [] or null raises AttributeError out of pb24.Records.read."""
        for file, text in itertools.product(("env.json", "checks.json"), ("[]", "null")):
            with self.subTest(file=file, text=text):
                self.corrupt_record(file, text)

    # Claim 5: signals.

    def test_c05_signal_during_a_run_stops_after_it(self):
        """Claim 5: SIGINT, SIGTERM and SIGHUP sent while a run is current give 130, 143 and 129 and no later run."""
        self.install_tree()
        names = plan_names()
        for signame, code in (("SIGINT", 130), ("SIGTERM", 143), ("SIGHUP", 129)):
            with self.subTest(signal=signame):
                shutil.rmtree(self.root / "results", ignore_errors=True)
                for leftover in ("started.txt", "cleaned.txt"):
                    (self.root / leftover).unlink(missing_ok=True)
                status, _, err = self.finish(self.spawn("--block", "4", env=self.hooks(
                    hook(names[0], pre=[["invalid"]], status=1), hook(names[1], pre=[["kill", signame]]))))
                self.assertEqual((status, self.started_names()), (code, names[:2]), err)
                self.assertTrue((self.root / "cleaned.txt").exists(), "the driver left before the pilot finished")
                self.assertIn(f"invalid runs:\n{names[0]}: k6 exit code 99", err)

    def test_c05_signal_between_runs_stops_before_the_next_run(self):
        """Claim 5: a signal that lands in the docker check of run 2 starts no run 2; status is the signal's."""
        self.install_tree()
        names = plan_names()
        for signame, codes in (("INT", (130,)), ("TERM", (-15, 143)), ("HUP", (-1, 129))):
            with self.subTest(signal=signame):
                shutil.rmtree(self.root / "results", ignore_errors=True)
                (self.root / "started.txt").unlink(missing_ok=True)
                (self.base / "docker.count").unlink(missing_ok=True)
                self.docker_stub(f"[ $n = 2 ] && kill -{signame} $PPID; echo '{pb25.DOCKER}'")
                status, _, err = self.finish(self.spawn("--block", "4"))
                self.assertIn(status, codes, err)
                self.assertEqual(self.started_names(), names[:1])

    def test_c05_invalid_list_survives_a_sigterm_between_runs(self):
        """Claim 4 and 5 (fixed): SIGTERM or SIGHUP between runs kills the driver by default, so the invalid-run list is lost."""
        self.install_tree()
        names = plan_names()
        self.docker_stub(f"[ $n = 2 ] && kill -TERM $PPID; echo '{pb25.DOCKER}'")
        _, _, err = self.finish(self.spawn("--block", "4", env=self.hooks(hook(names[0], pre=[["invalid"]], status=1))))
        self.assertIn(f"invalid runs:\n{names[0]}", err)

    # Claim 6: --dry-run starts nothing.

    def test_c06_dry_run_touches_nothing_even_without_docker(self):
        """Claim 6: no lock, no Docker, git, go, pmset, probe or pilot call, no file written, with docker off PATH."""
        self.install_tree()
        empty, stubs = self.base / "empty", self.base / "stubs"
        empty.mkdir()
        stubs.mkdir()
        touch = shutil.which("touch")
        for tool in ("docker", "go", "pmset"):
            (stubs / tool).write_text(f"#!/bin/sh\ntouch '{self.base / (tool + '.called')}'\n")
            (stubs / tool).chmod(0o755)
        marks = {"HOST_PROBE": shlex.join([touch, str(self.base / "probe.called")]),
                 "PILOT_COMMAND": shlex.join([touch, str(self.base / "pilot.called")])}

        def tree():
            return sorted(str(path) for path in self.root.rglob("*") if ".git" not in path.parts)

        before = tree()
        for path, argv, count in ((empty, (), 98), (stubs, (), 98), (empty, ("--block", "5", "--block", "4"), 14)):
            with self.subTest(path=path.name, argv=argv):
                result = subprocess.run(
                    [sys.executable, str(self.root / "experiments/analysis/pb25.py"), "run", "demo", "--dry-run", *argv],
                    cwd=self.root, capture_output=True, text=True, timeout=60,
                    env=dict(os.environ, HOME=str(self.home), PYTHONDONTWRITEBYTECODE="1", PATH=str(path), **marks))
                self.assertEqual((result.returncode, len(result.stdout.splitlines())), (0, count), result.stderr)
                self.assertEqual((list(self.home.iterdir()), tree()), ([], before))
                self.assertEqual(sorted(p.name for p in self.base.glob("*.called")), [])

    # Claim 7: --block.

    def test_c07_every_block_selection_matches_the_full_plan(self):
        """Claim 7: any subset, order and repetition of blocks, as repeated flags or lists, equals the filtered full plan."""
        full = pb25.plan("demo")
        for size in range(1, 6):
            for blocks in itertools.combinations(range(1, 6), size):
                expected = [run for run in full if int(run[1]["SEED"]) in blocks]
                reversed_twice = [*reversed(blocks), *blocks]
                for argv in (["--block", *map(str, reversed_twice)],
                             [flag for block in reversed_twice for flag in ("--block", str(block))],
                             ["--block", str(blocks[0]), "--block", *map(str, blocks[1:])] if len(blocks) > 1 else ["--block", str(blocks[0])]):
                    with self.subTest(argv=argv):
                        args = pb25.parse_args(["run", "demo", *argv])
                        self.assertEqual(pb25.plan("demo", args.block or pb25.BLOCKS), expected)

    def test_c07_blocks_0_and_6_and_other_forms_are_rejected(self):
        """Claim 7: 0, 6, a bad item in a list, an empty list, a comma list and a non-number exit 2, before the lock."""
        self.install_tree()
        for argv in (["--block", "0"], ["--block", "6"], ["--block", "1", "6"], ["--block", "4", "--block", "0"],
                     ["--block"], ["--block", "1,2"], ["--block", "x"], ["--block", "-1"]):
            with self.subTest(argv=argv):
                result = subprocess.run(
                    [sys.executable, str(self.root / "experiments/analysis/pb25.py"), "run", "demo", *argv],
                    cwd=self.root, capture_output=True, text=True, timeout=60,
                    env=dict(os.environ, HOME=str(self.home), PYTHONDONTWRITEBYTECODE="1", **GO_ENV))
                self.assertEqual((result.returncode, self.started(), list(self.home.iterdir())), (2, [], []), result.stderr)

    # Claim 8: dirty inputs and a moving commit.

    def test_c08_dirty_run_inputs_stop_before_the_next_run(self):
        """Claim 8: a file under any run-input path made dirty after run 2 stops the campaign before run 3; also at the start."""
        names = plan_names()
        for path in ("cmd/x", "internal/x", "config/x", "deploy/x", "experiments/x", "go.mod", "go.sum"):
            with self.subTest(path=path):
                shutil.rmtree(self.root / "results", ignore_errors=True)
                (self.root / "started.txt").unlink(missing_ok=True)
                status, message = self.run_main("--block", "4", env=self.hooks(hook(names[1], post=[["touch", path]])))
                self.assertEqual((status, self.started_names()), (1, names[:2]))
                self.assertIn("clean run inputs", message)
                (self.root / "started.txt").unlink()
                self.assertEqual(self.run_main("--block", "4")[0], 1)  # still dirty: refused at the start
                self.assertEqual(self.started(), [])
                (self.root / path).unlink()

    def test_c08_a_commit_between_two_runs_stops_before_the_next_run(self):
        """Claim 8: HEAD moving after run 2 (tree clean) stops the campaign before run 3."""
        names = plan_names()
        status, message = self.run_main("--block", "4", env=self.hooks(hook(names[1], post=[["commit"]])))
        self.assertEqual((status, self.started_names()), (1, names[:2]))
        self.assertIn("git_commit changed during stage", message)

    # Claim 9: the lab lock is held for the whole real campaign.

    def test_c09_second_campaign_is_refused_while_a_run_is_in_progress(self):
        """Claim 9: with run 1 current, a second campaign exits 1 with 'lab is locked' and starts nothing; dry-run still works."""
        self.install_tree()
        names = plan_names()
        first = self.spawn("--block", "4", env=self.hooks(hook(names[0], pre=[["wait", str(self.go)]])))
        self.wait_for(lambda: self.started_names() == names[:1], "run 1 to start")
        second = subprocess.run(
            [sys.executable, str(self.root / "experiments/analysis/pb25.py"), "run", "other", "--block", "4"],
            cwd=self.root, capture_output=True, text=True, timeout=90,
            env=dict(os.environ, HOME=str(self.home), PYTHONDONTWRITEBYTECODE="1", **GO_ENV))
        dry = subprocess.run(
            [sys.executable, str(self.root / "experiments/analysis/pb25.py"), "run", "other", "--block", "4", "--dry-run"],
            cwd=self.root, capture_output=True, text=True, timeout=60,
            env=dict(os.environ, HOME=str(self.home), PYTHONDONTWRITEBYTECODE="1"))
        self.assertEqual(self.started_names(), names[:1])
        self.assertEqual(second.returncode, 1, second.stderr)
        self.assertIn("lab is locked", second.stderr)
        self.assertEqual((dry.returncode, len(dry.stdout.splitlines())), (0, 7))
        self.go.touch()
        status, _, err = self.finish(first)
        self.assertEqual((status, self.started_names()), (0, names), err)
        self.assertTrue(all(run["fd9"] and run["locked"] for run in self.started()), self.started())

    def test_c09_second_campaign_is_refused_between_two_runs(self):
        """Claim 9: while the first campaign sits in the docker check of run 2 (no pilot running), the lock is still held."""
        self.install_tree()
        blocked = self.base / "blocked"
        self.docker_stub(f"if [ $n = 2 ]; then touch '{blocked}'; i=0; while [ ! -e '{self.go}' ] && [ $i -lt 600 ]; do "
                         f"i=$((i + 1)); sleep 0.1; done; fi; echo '{pb25.DOCKER}'")
        first = self.spawn("--block", "4")
        self.wait_for(blocked.exists, "the docker check of run 2")
        second = subprocess.run(
            [sys.executable, str(self.root / "experiments/analysis/pb25.py"), "run", "other", "--block", "4"],
            cwd=self.root, capture_output=True, text=True, timeout=90,
            env=dict(os.environ, HOME=str(self.home), PYTHONDONTWRITEBYTECODE="1", **GO_ENV))
        self.assertEqual((second.returncode, len(self.started())), (1, 1), second.stderr)
        self.assertIn("lab is locked", second.stderr)
        self.go.touch()
        self.assertEqual(self.finish(first)[0], 0)

    # Claim 10: order randomisation.

    def test_c10_policy_order_ignores_hash_seed_prefix_and_global_random_state(self):
        """Claim 10: the policy order is identical for any PYTHONHASHSEED, prefix and random.seed()."""
        code = "import json, sys, pb25; print(json.dumps([env['POLICY'] for _, env in pb25.plan(sys.argv[1])]))"
        orders = set()
        for hash_seed, prefix in itertools.product(("0", "1", "4242", "random"), ("demo", "x", "zz-long-prefix-9")):
            orders.add(subprocess.check_output(
                [sys.executable, "-c", code, prefix], cwd=Path(pb25.__file__).parent, text=True,
                env=dict(os.environ, PYTHONHASHSEED=hash_seed, PYTHONDONTWRITEBYTECODE="1")))
        self.assertEqual(len(orders), 1)
        self.assertEqual(json.loads(orders.pop()), [env["POLICY"] for _, env in pb25.plan("demo")])
        import random
        state = random.getstate()
        self.addCleanup(random.setstate, state)
        random.seed(1)
        first = pb25.plan("demo")
        random.seed(2)
        self.assertEqual(first, pb25.plan("demo"))


if __name__ == "__main__":
    unittest.main()
