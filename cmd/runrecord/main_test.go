package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestExec(t *testing.T) {
	if os.Getenv("RUNRECORD_EXEC_TEST") == "yes" {
		signal.Ignore(syscall.SIGINT)
		os.Args = []string{"runrecord", "exec", "sh", "-c", `kill -INT "$$"; ps -o pid=,pgid= -p "$$"; exit 42`}
		main()
	}

	for _, tc := range []struct {
		name     string
		procAttr *syscall.SysProcAttr
		exit     int
	}{
		{name: "new group", exit: 42},
		{name: "session leader", procAttr: &syscall.SysProcAttr{Setsid: true}, exit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestExec$")
			cmd.Env = append(os.Environ(), "RUNRECORD_EXEC_TEST=yes")
			cmd.SysProcAttr = tc.procAttr
			output, err := cmd.CombinedOutput()
			var status *exec.ExitError
			if !errors.As(err, &status) || status.ExitCode() != tc.exit {
				t.Fatalf("want exit %d, got %v: %s", tc.exit, err, output)
			}
			if tc.procAttr != nil {
				if !strings.Contains(string(output), "set process group") {
					t.Fatalf("missing process group error: %s", output)
				}
			} else if got, want := strings.Join(strings.Fields(string(output)), " "), strconv.Itoa(cmd.Process.Pid); got != want+" "+want {
				t.Errorf("PID and process group = %q, want both to match the original child PID %s", got, want)
			}
		})
	}
}

func TestExecMissingCommand(t *testing.T) {
	for _, args := range [][]string{{"exec"}, {"exec", "./missing-command"}} {
		if code, err := run(args); code == 0 || err == nil {
			t.Errorf("run(%q) = (%d, %v), want a non-zero status and error", args, code, err)
		}
	}
}

func TestRebuildCommand(t *testing.T) {
	dir := t.TempDir()
	env := map[string]any{
		"name":        "cli-rebuild",
		"scenario":    "pilot",
		"started_at":  "2026-12-01T00:00:00Z",
		"git_commit":  strings.Repeat("a", 40),
		"config_hash": strings.Repeat("b", 64),
		"containers": []map[string]any{
			{"name": "cloudadapt-k6-cli-rebuild", "status": "exited", "cpuset_cpus": "0,1"},
			{"name": "proxy", "status": "running", "cpuset_cpus": "2"},
			{"name": "worker1", "status": "running", "cpuset_cpus": "3"},
			{"name": "worker2", "status": "running", "cpuset_cpus": "4"},
			{"name": "worker3", "status": "running", "cpuset_cpus": "5"},
		},
		"load": map[string]any{"policy": "rr", "seed": 1, "rate_per_s": 200},
	}
	checks := map[string]any{
		"fallback_rate":   "not_applicable",
		"run_valid":       true,
		"invalid_reasons": []string{},
	}
	summary := map[string]any{
		"metrics": map[string]any{
			"http_reqs{scenario:measure}":          map[string]any{"count": 10},
			"measured_successful_requests":         map[string]any{"count": 10},
			"dropped_iterations{scenario:measure}": map[string]any{"count": 0},
			"measured_success_duration":            map[string]any{"p(50)": 1.0, "p(95)": 2.0, "p(99)": 3.0},
		},
	}
	writeJSON := func(targetDir, name string, v any) {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(targetDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(dir, "env.json", env)
	writeJSON(dir, "checks.json", checks)
	writeJSON(dir, "summary.json", summary)
	if err := os.WriteFile(filepath.Join(dir, "k6.log"), []byte("measure_start\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	csvPath := filepath.Join(t.TempDir(), "runs.csv")
	if code, err := run([]string{"rebuild", dir, csvPath}); code != 0 || err != nil {
		t.Fatalf("run(rebuild) = (%d, %v), want (0, nil)", code, err)
	}
	data, err := os.ReadFile(csvPath)
	if err != nil || !strings.Contains(string(data), "cli-rebuild,2026-12-01T00:00:00Z") {
		t.Fatalf("unexpected runs.csv (%v): %s", err, data)
	}
	if code, err := run([]string{"rebuild"}); code != 2 || err == nil {
		t.Fatalf("run(rebuild missing args) = (%d, %v), want (2, non-nil)", code, err)
	}
	if code, err := run([]string{"rebuild", t.TempDir(), csvPath}); code != 1 || err == nil {
		t.Fatalf("run(rebuild missing files) = (%d, %v), want (1, non-nil)", code, err)
	}

	hollowDir := t.TempDir()
	writeJSON(hollowDir, "env.json", env)
	writeJSON(hollowDir, "checks.json", checks)
	if code, err := run([]string{"rebuild", hollowDir, csvPath}); code != 1 || err == nil {
		t.Fatalf("run(rebuild hollow) = (%d, %v), want (1, non-nil)", code, err)
	}
	after, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(data) {
		t.Fatalf("csv changed on failed rebuild:\nbefore: %s\nafter:  %s", data, after)
	}
}
