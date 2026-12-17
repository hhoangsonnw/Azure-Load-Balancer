package experiments

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func benchmarkEnv(t *testing.T, home string) []string {
	t.Helper()
	names := []string{"GOCACHE", "GOMODCACHE", "GOPATH"}
	output, err := exec.Command("go", append([]string{"env"}, names...)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	values := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	if len(values) != len(names) {
		t.Fatalf("unexpected go env output: %q", output)
	}
	env := append(os.Environ(), "HOME="+home)
	for i, name := range names {
		env = append(env, name+"="+values[i])
	}
	return env
}

func runBenchmark(t *testing.T, seed, failPolicy, failStatus string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	pilot := filepath.Join(dir, "pilot")
	script := "#!/bin/bash\nprintf '%s\\n' \"$POLICY\" >> \"$CALL_LOG\"\nif [[ $POLICY == \"$FAIL_POLICY\" ]]; then exit \"$FAIL_STATUS\"; fi\n"
	if err := os.WriteFile(pilot, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "benchmark.sh", "fixed")
	cmd.Env = append(benchmarkEnv(t, dir), "RATE=1", "VUS=1", "DURATION=1s", "PILOT_COMMAND="+pilot,
		"CALL_LOG="+logPath, "SEED="+seed, "FAIL_POLICY="+failPolicy, "FAIL_STATUS="+failStatus)
	output, err := cmd.CombinedOutput()
	if data, readErr := os.ReadFile(logPath); readErr == nil {
		return string(data) + "\n---OUTPUT---\n" + string(output), err
	}
	return string(output), err
}

func TestBenchmarkRunner(t *testing.T) {
	first, err := runBenchmark(t, "12", "", "0")
	if err != nil {
		t.Fatalf("benchmark: %v\n%s", err, first)
	}
	second, err := runBenchmark(t, "12", "", "0")
	if err != nil {
		t.Fatalf("benchmark second run: %v\n%s", err, second)
	}
	firstCalls, firstOutput := strings.SplitN(first, "\n---OUTPUT---\n", 2)[0], strings.SplitN(first, "\n---OUTPUT---\n", 2)[1]
	secondCalls, secondOutput := strings.SplitN(second, "\n---OUTPUT---\n", 2)[0], strings.SplitN(second, "\n---OUTPUT---\n", 2)[1]
	if firstCalls != secondCalls {
		t.Fatalf("same seed orders differ: %q / %q", firstCalls, secondCalls)
	}
	policies := strings.Fields(firstCalls)
	if len(policies) != 6 {
		t.Fatalf("calls = %q, want six", firstCalls)
	}
	seen := map[string]bool{}
	for _, policy := range policies {
		if seen[policy] {
			t.Errorf("policy %q repeated", policy)
		}
		seen[policy] = true
	}
	for _, policy := range []string{"rr", "wrr", "lr", "lrt", "p2c", "halb"} {
		if !seen[policy] {
			t.Errorf("missing policy %q", policy)
		}
	}
	order := func(output string) string {
		for _, line := range strings.Split(output, "\n") {
			if strings.HasPrefix(line, "Benchmark order ") {
				return line
			}
		}
		return ""
	}
	if order(firstOutput) == "" || order(firstOutput) != order(secondOutput) {
		t.Fatalf("printed orders differ: %q / %q", order(firstOutput), order(secondOutput))
	}
}

func TestBenchmarkOverridesInheritedPilotSettings(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	pilot := filepath.Join(dir, "pilot")
	script := "#!/bin/bash\nprintf '%s|%s|%s|%s|%s|%s|%s\\n' \"$POLICY\" \"$TARGET\" \"$WEAK\" \"$WARMUP\" \"$MIX\" \"${HIGH_RATE-}\" \"${FAULTS-}\" >> \"$CALL_LOG\"\n"
	if err := os.WriteFile(pilot, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "benchmark.sh", "fixed")
	cmd.Env = append(benchmarkEnv(t, dir), "RATE=1", "VUS=1", "DURATION=1s", "PILOT_COMMAND="+pilot,
		"CALL_LOG="+logPath, "TARGET=http://worker1:8080", "WEAK=a", "WARMUP=0s", "MIX=hostile",
		"HIGH_RATE=5580", "FAULTS=worker1:10:20")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("benchmark: %v\n%s", err, output)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 6 {
		t.Fatalf("pilot calls = %q, want six", calls)
	}
	for _, line := range lines {
		fields := strings.Split(line, "|")
		if len(fields) != 7 || fields[1] != "http://proxy:8080" || fields[2] != "none" || fields[3] != "30s" || fields[4] != "e04" || fields[5] != "" || fields[6] != "" {
			t.Errorf("pilot received %q, want forced proxy/equal-worker/warm-up/mix settings and empty HIGH_RATE/FAULTS", line)
		}
	}
}

func TestBenchmarkContinuesAfterFailure(t *testing.T) {
	output, err := runBenchmark(t, "4", "lr", "1")
	if err == nil || len(strings.Fields(strings.SplitN(output, "\n---OUTPUT---\n", 2)[0])) != 6 || !strings.Contains(output, "Failed policies: lr") {
		t.Fatalf("failed run did not continue and report: err=%v output=%s", err, output)
	}
}

func TestBenchmarkStopsOnInterruptStatus(t *testing.T) {
	for _, status := range []string{"129", "130", "143"} {
		t.Run(status, func(t *testing.T) {
			output, err := runBenchmark(t, "9", "rr", status)
			if err == nil || len(strings.Fields(strings.SplitN(output, "\n---OUTPUT---\n", 2)[0])) != 1 {
				t.Fatalf("interrupt did not stop after one policy: err=%v output=%s", err, output)
			}
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != mustStatus(t, status) {
				t.Fatalf("exit = %v, want %s", err, status)
			}
		})
	}
}

func TestBenchmarkStopsOnSignalReceivedWhilePilotRuns(t *testing.T) {
	for _, signal := range []struct {
		name string
		code int
	}{
		{name: "INT", code: 130},
		{name: "TERM", code: 143},
		{name: "HUP", code: 129},
	} {
		t.Run(signal.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "calls")
			pilot := filepath.Join(dir, "pilot")
			script := "#!/bin/bash\nprintf '%s\\n' \"$POLICY\" >> \"$CALL_LOG\"\n" +
				"if [[ ! -e \"$CALL_LOG.once\" ]]; then touch \"$CALL_LOG.once\"; kill -" + signal.name + " \"$PPID\"; sleep 0.5; fi\nexit 0\n"
			if err := os.WriteFile(pilot, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "benchmark.sh", "fixed")
			cmd.Env = append(benchmarkEnv(t, dir), "RATE=1", "VUS=1", "DURATION=1s", "PILOT_COMMAND="+pilot,
				"CALL_LOG="+logPath, "SEED=9")
			output, err := cmd.CombinedOutput()
			calls, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatalf("read pilot calls: %v\n%s", readErr, output)
			}
			if len(strings.Fields(string(calls))) != 1 {
				t.Fatalf("ran more than one pilot: calls=%q output=%s", calls, output)
			}
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != signal.code {
				t.Fatalf("exit = %v, want %d; output=%s", err, signal.code, output)
			}
		})
	}
}

func mustStatus(t *testing.T, status string) int {
	t.Helper()
	if status == "129" {
		return 129
	}
	if status == "130" {
		return 130
	}
	return 143
}
