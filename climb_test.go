package repo_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const climbPilotStub = `#!/bin/bash
set -eu
printf '%s' "$1" >> "$CLIMB_CAPTURE"
for field in "$RESULTS" "$TARGET" "$MIX" "$WEAK" "$WARMUP" "$POLICY" "$SEED" "$VUS" "$FAULTS" "$PROXY_CONFIG" "$WORKER_CONFIG" "$ASSIGNMENT_LOG" "$RATE" "$DURATION" "$SCENARIO"; do
    printf '|%s' "$field" >> "$CLIMB_CAPTURE"
done
printf '\n' >> "$CLIMB_CAPTURE"
if [[ -n ${CLIMB_SIGNAL:-} ]]; then exit "$CLIMB_SIGNAL"; fi
if [[ -n ${CLIMB_NO_ROW:-} ]]; then exit 1; fi
case $CLIMB_CASE:$RATE in
    continue:100|continue:200|continue:300|continue:400|continue:500|continue:600|continue:700|continue:800|continue:900|continue:1000) valid=true; successes=10000; attempts=10000; reason=not_applicable ;;
    continue:*) valid=false; successes=9000; attempts=10000; reason='generator failed, with comma' ;;
    invalid:*) valid=false; successes=10000; attempts=10000; reason='k6 exit code not 0, from record' ;;
    low:*) valid=true; successes=9999; attempts=9999; reason=not_applicable ;;
    exact:100) valid=true; successes=10098; attempts=10200; reason=not_applicable ;;
    exact:*) valid=false; successes=9000; attempts=10000; reason='generator failed' ;;
    share:100) valid=true; successes=10000; attempts=10102; reason=not_applicable ;;
    share:*) valid=false; successes=9000; attempts=10000; reason='generator failed' ;;
    nonnumeric:*) valid=true; successes=unavailable; attempts=unavailable; reason=not_applicable ;;
    none:*) valid=false; successes=9000; attempts=10000; reason='generator failed' ;;
    *) exit 8 ;;
esac
python3 - "$1" "$valid" "$successes" "$attempts" "$reason" "$CLIMB_CSV" <<'PY'
import csv, os, sys
run_id, valid, successes, attempts, reason, path = sys.argv[1:]
header = "` + pilotCSVHeader + `".split(",")
row = ["unavailable"] * 25
row[0], row[9], row[10], row[21], row[22] = run_id, attempts, successes, valid, reason
exists = os.path.exists(path)
with open(path, "a", newline="", encoding="utf-8") as output:
    writer = csv.writer(output)
    if not exists:
        writer.writerow(header)
    writer.writerow(row)
PY
exit 1
`

func runClimb(t *testing.T, mode, pilotCase string, extra ...string) (string, string, int, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "repo with spaces")
	experiments := filepath.Join(root, "experiments")
	results := filepath.Join(root, "results", "pilot")
	if err := os.MkdirAll(experiments, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(experiments, "climb.sh"), mustRead(t, "experiments/climb.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLabFixture(t, filepath.Join(experiments, "lab-lock.sh"), mustRead(t, "experiments/lab-lock.sh"))
	bin := filepath.Join(dir, "bin")
	writeLabFixture(t, filepath.Join(bin, "go"), []byte(fixtureGo))
	tool := buildLabTestTool(t, "./cmd/lablock")
	stub := filepath.Join(dir, "pilot-stub.sh")
	if err := os.WriteFile(stub, []byte(climbPilotStub), 0o755); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(dir, "capture")
	var stdout, stderr bytes.Buffer
	ctx, cancel := contextWithTimeout(t)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", filepath.Join(experiments, "climb.sh"), "climb", mode)
	cmd.Dir = dir
	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "PILOT_COMMAND=" + stub,
		"HOME=" + filepath.Join(dir, "home"), "LABLOCK_TOOL=" + tool,
		"CLIMB_CAPTURE=" + capture, "CLIMB_CSV=" + filepath.Join(results, "runs.csv"), "CLIMB_CASE=" + pilotCase,
		"RESULTS=wrong", "TARGET=wrong", "MIX=wrong", "WEAK=a", "WARMUP=55s", "POLICY=halb", "SEED=44",
		"VUS=1", "FAULTS=worker1:1:2", "PROXY_CONFIG=wrong", "WORKER_CONFIG=wrong", "ASSIGNMENT_LOG=true",
		"RATE=999", "DURATION=2s", "SCENARIO=wrong"}
	for _, item := range extra {
		switch item {
		case "SEED_FOLDER":
			if err := os.MkdirAll(filepath.Join(results, "climb-100"), 0o755); err != nil {
				t.Fatal(err)
			}
		case "SEED_ROW":
			if err := os.MkdirAll(results, 0o755); err != nil {
				t.Fatal(err)
			}
			file, err := os.Create(filepath.Join(results, "runs.csv"))
			if err != nil {
				t.Fatal(err)
			}
			writer := csv.NewWriter(file)
			_ = writer.Write(strings.Split(pilotCSVHeader, ","))
			row := make([]string, 25)
			row[0] = "climb-100"
			_ = writer.Write(row)
			writer.Flush()
			_ = file.Close()
		default:
			env = append(env, item)
		}
	}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("climb timed out: %v\nstdout:\n%s\nstderr:\n%s", ctx.Err(), stdout.String(), stderr.String())
	}
	exit := 0
	if err != nil {
		if status, ok := err.(*exec.ExitError); ok {
			exit = status.ExitCode()
		} else {
			t.Fatal(err)
		}
	}
	log, _ := os.ReadFile(filepath.Join(results, "climb-climb.log"))
	data, _ := os.ReadFile(capture)
	return string(stdout.Bytes()), string(data), exit, string(log) + string(stderr.Bytes())
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func contextWithTimeout(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 10*time.Second)
}

func TestClimbDurationsAndContinue(t *testing.T) {
	stdout, capture, exit, log := runClimb(t, "three", "continue")
	if exit != 0 || !strings.Contains(stdout, "sustainable_rate=1000") || !strings.Contains(log, "sustainable_rate=1000") {
		t.Fatalf("exit=%d stdout=%s log=%s", exit, stdout, log)
	}
	for _, output := range []string{stdout, log} {
		if !strings.Contains(output, "prefix=climb mode=three proxy_config=config/proxy.compose.json") ||
			!strings.Contains(output, "run_id=climb-100 rate=100 duration=110s") {
			t.Fatalf("missing climb metadata or run ID: %s", output)
		}
	}
	if !strings.Contains(stdout, "rate=100 duration=110s") || !strings.Contains(stdout, "rate=200 duration=60s") ||
		!strings.Contains(stdout, "rate=300 duration=60s") || !strings.Contains(stdout, "rate=1000 duration=60s") ||
		strings.Count(capture, "\n") != 11 {
		t.Fatalf("durations or continuation incorrect:\n%s\n%s", stdout, capture)
	}
	if !strings.Contains(stdout, "generator failed, with comma") || !strings.Contains(stdout, "successes below 10000") {
		t.Fatalf("failure labels missing from CSV row: %s", stdout)
	}
}

func TestClimbPassesExactly99Percent(t *testing.T) {
	stdout, capture, exit, _ := runClimb(t, "three", "exact")
	if exit != 0 || strings.Count(capture, "\n") != 2 ||
		!strings.Contains(stdout, "rate=100 duration=110s run_valid=true successes=10098 attempts=10200 PASS") ||
		!strings.Contains(stdout, "sustainable_rate=100") {
		t.Fatalf("exit=%d capture=%q stdout=%s", exit, capture, stdout)
	}
}

func TestClimbStopsOnCriterion(t *testing.T) {
	tests := []struct {
		name, pilotCase, label string
	}{
		{name: "invalid run", pilotCase: "invalid", label: "k6 exit code not 0, from record"},
		{name: "below 10000", pilotCase: "low", label: "successes below 10000"},
		{name: "below 99 percent", pilotCase: "share", label: "success share below 99%"},
		{name: "none", pilotCase: "none", label: "sustainable_rate=none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, capture, exit, _ := runClimb(t, "three", tt.pilotCase)
			if exit != 0 || strings.Count(capture, "\n") != 1 || !strings.Contains(stdout, tt.label) {
				t.Fatalf("exit=%d capture=%q stdout=%s", exit, capture, stdout)
			}
			if tt.pilotCase != "none" && !strings.Contains(stdout, "sustainable_rate=none") {
				t.Fatalf("missing no-pass summary: %s", stdout)
			}
		})
	}
}

func TestClimbFailClosed(t *testing.T) {
	for _, status := range []string{"129", "130", "143"} {
		t.Run("signal-"+status, func(t *testing.T) {
			stdout, _, exit, _ := runClimb(t, "three", "continue", "CLIMB_SIGNAL="+status)
			if exit != mustAtoi(t, status) || strings.Contains(stdout, "sustainable_rate=") {
				t.Fatalf("exit=%d stdout=%s", exit, stdout)
			}
		})
	}
	t.Run("missing row", func(t *testing.T) {
		stdout, _, exit, _ := runClimb(t, "three", "continue", "CLIMB_NO_ROW=1")
		if exit == 0 || strings.Contains(stdout, "sustainable_rate=") {
			t.Fatalf("exit=%d stdout=%s", exit, stdout)
		}
	})
	t.Run("valid row non numeric", func(t *testing.T) {
		stdout, _, exit, _ := runClimb(t, "three", "nonnumeric")
		if exit == 0 || strings.Contains(stdout, "sustainable_rate=") {
			t.Fatalf("exit=%d stdout=%s", exit, stdout)
		}
	})
	for _, seed := range []string{"SEED_FOLDER", "SEED_ROW"} {
		t.Run("existing-"+seed, func(t *testing.T) {
			stdout, capture, exit, _ := runClimb(t, "three", "continue", seed)
			if exit == 0 || capture != "" || strings.Contains(stdout, "sustainable_rate=") {
				t.Fatalf("exit=%d capture=%q stdout=%s", exit, capture, stdout)
			}
		})
	}
}

func mustAtoi(t *testing.T, value string) int {
	t.Helper()
	var result int
	if _, err := fmt.Sscan(value, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestClimbOverridesInheritedPilotVariables(t *testing.T) {
	_, capture, exit, _ := runClimb(t, "three", "invalid")
	if exit != 0 {
		t.Fatalf("exit=%d", exit)
	}
	fields := strings.Split(strings.TrimSpace(capture), "|")
	want := []string{"climb-100", "results/pilot", "http://proxy:8080", "light", "none", "30s", "rr", "1", "50", "", "config/proxy.compose.json", "config/worker.json", "false", "100", "110s", "climb"}
	if len(fields) != len(want) {
		t.Fatalf("captured %d fields, want %d: %q", len(fields), len(want), capture)
	}
	for i := range want {
		if fields[i] != want[i] {
			t.Errorf("field %d = %q, want %q", i, fields[i], want[i])
		}
	}
}

func TestClimbTwoWorkerConfig(t *testing.T) {
	stdout, capture, exit, log := runClimb(t, "two", "invalid")
	if exit != 0 || !strings.Contains(capture, "|config/proxy.two-workers.json|") {
		t.Fatalf("exit=%d captured=%q", exit, capture)
	}
	for _, output := range []string{stdout, log} {
		if !strings.Contains(output, "prefix=climb mode=two proxy_config=config/proxy.two-workers.json") ||
			!strings.Contains(output, "run_id=climb-100 rate=100 duration=110s") {
			t.Fatalf("missing climb metadata or run ID: %s", output)
		}
	}
}

func TestClimbRefusesExistingRun(t *testing.T) {
	stdout, capture, exit, _ := runClimb(t, "three", "continue", "SEED_FOLDER")
	if exit == 0 || capture != "" || strings.Contains(stdout, "sustainable_rate=") {
		t.Fatalf("exit=%d capture=%q stdout=%s", exit, capture, stdout)
	}
}
