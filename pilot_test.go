package repo_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestComposeCPUPinning(t *testing.T) {
	want := map[string]string{"k6": "0,1", "proxy": "2", "worker1": "3", "worker2": "4", "worker3": "5"}
	// Monitoring shares the two CPUs that no measured service may use.
	monitoring := map[string]string{"prometheus": "prom/prometheus:v3.16.0", "grafana": "grafana/grafana:13.3.2"}
	file, err := os.Open("deploy/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	services := make(map[string]map[string]string)
	header := regexp.MustCompile(`^  ([^ #][^:]*):(?:\s|$)`)
	property := regexp.MustCompile(`^    (cpuset|profiles|image):\s*(.*)$`)
	scanner := bufio.NewScanner(file)
	inServices, service := false, ""
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			inServices, service = line == "services:", ""
		}
		if !inServices {
			continue
		}
		if match := header.FindStringSubmatch(line); match != nil {
			service = strings.Trim(match[1], "\"'")
			if (want[service] == "" && monitoring[service] == "") || services[service] != nil {
				t.Fatalf("unknown or repeated Compose service %q", service)
			}
			services[service] = make(map[string]string)
			continue
		}
		if match := property.FindStringSubmatch(line); match != nil && service != "" {
			if _, exists := services[service][match[1]]; exists {
				t.Fatalf("%s declares %s twice", service, match[1])
			}
			services[service][match[1]] = strings.Trim(strings.TrimSpace(match[2]), "\"'")
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	used := make(map[string]string)
	for service, cpuset := range want {
		got := services[service]["cpuset"]
		if got != cpuset {
			t.Fatalf("%s cpuset = %q, want %q", service, got, cpuset)
		}
		for _, cpu := range strings.Split(got, ",") {
			if cpu == "6" || cpu == "7" || used[cpu] != "" {
				t.Errorf("%s uses reserved or shared CPU %s", service, cpu)
			}
			used[cpu] = service
		}
	}
	for name, image := range monitoring {
		got := services[name]
		if got["cpuset"] != "6,7" || got["profiles"] != "[monitoring]" || got["image"] != image {
			t.Errorf("%s = %v, want CPUs 6,7, the monitoring profile and image %s", name, got, image)
		}
	}
	if k6 := services["k6"]; k6["profiles"] != "[pilot]" || k6["image"] != "grafana/k6:2.4.0" {
		t.Errorf("k6 profile or image differs from contract: %v", k6)
	}
}

func TestPilotScript(t *testing.T) {
	script, err := os.ReadFile("experiments/pilot.sh")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(script, []byte("set -m")) || bytes.Contains(script, []byte("set +m")) {
		t.Fatal("pilot.sh must not use Bash job control")
	}
	lockScript := mustRead(t, "experiments/lab-lock.sh")
	lockTool := buildLabTestTool(t, "./cmd/lablock")
	recordTool := filepath.Join(t.TempDir(), "runrecord")
	if output, err := exec.Command("go", "build", "-o", recordTool, "./cmd/runrecord").CombinedOutput(); err != nil {
		t.Fatalf("build runrecord: %v\n%s", err, output)
	}
	signalStub, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, env, diagnostic, existing string
		exit, k6Exit                    int
	}{
		{name: "missing-name", diagnostic: "Usage:", exit: 2},
		{name: "extra-argument", diagnostic: "Usage:", exit: 2},
		{name: "invalid-name", diagnostic: "Usage:", exit: 2},
		{name: "missing-rate", env: "RATE=", diagnostic: "RATE", exit: 2},
		{name: "invalid-rate", env: "RATE=0", diagnostic: "RATE", exit: 2},
		{name: "missing-vus", env: "VUS=", diagnostic: "VUS", exit: 2},
		{name: "invalid-vus", env: "VUS=-1", diagnostic: "VUS", exit: 2},
		{name: "missing-duration", env: "DURATION=", diagnostic: "DURATION", exit: 2},
		{name: "invalid-duration", env: "DURATION=1m", diagnostic: "DURATION", exit: 2},
		{name: "zero-duration", env: "DURATION=0s", diagnostic: "DURATION", exit: 2},
		{name: "invalid-min-success", env: "MIN_SUCCESS=1", diagnostic: "MIN_SUCCESS", exit: 2},
		{name: "short-warmup", env: "WARMUP=29s", diagnostic: "WARMUP", exit: 2},
		{name: "long-warmup", env: "WARMUP=61s", diagnostic: "WARMUP", exit: 2},
		{name: "fractional-warmup", env: "WARMUP=30.5s", diagnostic: "WARMUP", exit: 2},
		{name: "invalid-scenario", env: "SCENARIO=bad/name", diagnostic: "SCENARIO", exit: 2},
		{name: "reserved-scenario", env: "SCENARIO=not_applicable", diagnostic: "SCENARIO", exit: 2},
		{name: "invalid-results", env: "RESULTS=results/other", diagnostic: "RESULTS", exit: 2},
		{name: "existing-folder", existing: "folder", diagnostic: "Output already exists", exit: 2},
		{name: "existing-run-id", existing: "csv", diagnostic: "run_id already exists", exit: 2},
		{name: "locked-project", diagnostic: "Cannot acquire the pilot lock", exit: 1},
		{name: "pilot-results-locked", env: "RESULTS=results/pilot", diagnostic: "Cannot acquire the pilot lock", exit: 1},
		{name: "invalid-target", env: "TARGET=http://other:8080", diagnostic: "TARGET", exit: 2},
		{name: "invalid-weak", env: "WEAK=b", diagnostic: "WEAK", exit: 2},
		{name: "invalid-mix", env: "MIX=heavy", diagnostic: "MIX", exit: 2},
		{name: "prometheus-running", env: "MONITORING=prometheus", diagnostic: "Stop the lab's prometheus", exit: 2},
		{name: "grafana-running", env: "MONITORING=grafana", diagnostic: "Stop the lab's grafana", exit: 2},
		{name: "monitoring-unknown", env: "MONITORING=error", diagnostic: "Could not determine whether", exit: 2},
		{name: "foreign-prometheus-running", env: "FOREIGN_PROMETHEUS=1", diagnostic: "prometheus", exit: 2},
		{name: "foreign-grafana-running", env: "FOREIGN_IMAGE=registry.example:5000/grafana/grafana:latest", diagnostic: "grafana/grafana", exit: 2},
		{name: "foreign-grafana-digest", env: "FOREIGN_IMAGE=grafana/grafana@sha256:abcdef", diagnostic: "grafana/grafana", exit: 2},
		{name: "foreign-grafana-oss-running", env: "FOREIGN_IMAGE=grafana/grafana-oss:latest", diagnostic: "grafana/grafana-oss", exit: 2},
		{name: "foreign-grafana-enterprise-running", env: "FOREIGN_IMAGE=grafana/grafana-enterprise:latest", diagnostic: "grafana/grafana-enterprise", exit: 2},
		{name: "bitnami-grafana-running", env: "FOREIGN_IMAGE=bitnami/grafana", diagnostic: "bitnami/grafana", exit: 2},
		{name: "bitnami-prometheus-running", env: "FOREIGN_IMAGE=registry.example:5000/bitnami/prometheus:latest@sha256:abcdef", diagnostic: "bitnami/prometheus", exit: 2},
		{name: "ubuntu-grafana-running", env: "FOREIGN_IMAGE=ubuntu/grafana:latest", diagnostic: "ubuntu/grafana", exit: 2},
		{name: "foreign-k6-running", env: "FOREIGN_IMAGE=registry.example:5000/grafana/k6:latest"},
		{name: "foreign-loki-running", env: "FOREIGN_IMAGE=grafana/loki"},
		{name: "foreign-pushgateway-running", env: "FOREIGN_IMAGE=prom/pushgateway"},
		{name: "foreign-quay-prometheus-running", env: "FOREIGN_IMAGE=quay.io/prometheus/prometheus:v3.16.0", diagnostic: "quay.io/prometheus/prometheus", exit: 2},
		{name: "foreign-node-exporter-running", env: "FOREIGN_IMAGE=prom/node-exporter:latest"},
		{name: "unreadable-pmset", env: "PMSET_FAIL=1", exit: 1},
		{name: "sleep-warmup", env: "POWER_EVENT=17:00:15", exit: 1},
		{name: "sleep-last-second", env: "POWER_EVENT=17:01:30", exit: 1},
		{name: "sleep-before-record-write", env: "POWER_EVENT=17:01:31", exit: 1},
		{name: "invalid-seed-hex", env: "SEED=0x2", diagnostic: "SEED", exit: 2},
		{name: "invalid-seed-underscore", env: "SEED=1_000", diagnostic: "SEED", exit: 2},
		{name: "invalid-seed-leading-zero", env: "SEED=010", diagnostic: "SEED", exit: 2},
		{name: "invalid-seed-empty", env: "SEED=", diagnostic: "SEED", exit: 2},
		{name: "light-hex-seed", env: "SEED=0x2"},
		{name: "weak-a", env: "WEAK=a"},
		{name: "success"},
		{name: "legacy-driver-artifacts"},
		{name: "min-success-zero", env: "MIN_SUCCESS=0"},
		{name: "high-rate"},
		{name: "empty-high-rate", env: "HIGH_RATE="},
		{name: "high-rate-other-scenario", env: "HIGH_RATE=5580", diagnostic: "SCENARIO=E03", exit: 2},
		{name: "pilot-results", env: "RESULTS=results/pilot"},
		{name: "interrupted-int", env: "SIGNAL=INT", k6Exit: 130, exit: 130},
		{name: "interrupted-term", env: "SIGNAL=TERM", k6Exit: 143, exit: 143},
		{name: "interrupted-hup", env: "SIGNAL=HUP", k6Exit: 129, exit: 129},
		{name: "group-interrupted-term", env: "GROUP_SIGNAL=TERM", k6Exit: 105, exit: 143},
		{name: "measure-never-started", env: "SKIP_MEASURE=1", exit: 1},
		{name: "capture-failed", env: "LOGS_FAIL=1", exit: 1},
		{name: "tee-failed", env: "TEE_FAIL=1", exit: 1},
		{name: "empty-k6-log", env: "EMPTY_K6_LOG=1", exit: 1},
		{name: "empty-services-log", env: "EMPTY_LOGS=1", exit: 1},
		{name: "missing-readiness-event", env: "NO_READY_EVENT=1", exit: 1},
		{name: "signal-during-capture", env: "SIGNAL_PHASE=capture"},
		{name: "signal-during-metadata", env: "SIGNAL_PHASE=metadata"},
		{name: "signal-during-teardown", env: "SIGNAL_PHASE=teardown"},
		{name: "terminal-tostop"},
		{name: "stats-failed", env: "STATS_FAIL=1", exit: 1},
		{name: "inspect-failed", env: "INSPECT_FAIL=1", exit: 1},
		{name: "custom-load", env: "POLICY=quote\"\\\n\t\x01"},
		{name: "k6-threshold-failed", k6Exit: 99, exit: 99},
		{name: "stopped-worker-k6-failed", env: "STOPPED_SERVICE=worker2", diagnostic: "worker2 is not running", k6Exit: 99, exit: 99},
		{name: "stopped-worker-k6-passed", env: "STOPPED_SERVICE=worker2", diagnostic: "worker2 is not running", exit: 1},
		{name: "missing-worker", env: "MISSING_SERVICE=worker2", diagnostic: "worker2 has no inspectable container", exit: 1},
		{name: "uninspectable-worker", env: "UNINSPECTABLE_SERVICE=worker2", diagnostic: "worker2 has no inspectable container", exit: 1},
		{name: "missing-cpuset", env: "NO_CPUSET=worker2", diagnostic: "worker2 has an empty cpuset_cpus", exit: 1},
		{name: "unready-proxy", env: "HTTP_CODE=503", diagnostic: "after 30 attempts", exit: 1},
		{name: "failed-build", env: "UP_EXIT=1", exit: 1},
		{name: "failed-launch", env: "LAUNCH_FAILED=1", diagnostic: "k6 container never started", k6Exit: 125, exit: 125},
		{name: "missing-k6-at-launch", env: "LAUNCH_FAILED=missing", diagnostic: "k6 container never started", k6Exit: 125, exit: 125},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "repo with spaces")
			raw := filepath.Join(root, "results", "raw")
			bin := filepath.Join(dir, "bin")
			log := filepath.Join(dir, "calls")
			scriptPath := filepath.Join(root, "experiments", "pilot.sh")
			lock := filepath.Join(raw, ".pilot-lock")
			for _, path := range []string{raw, bin, filepath.Dir(scriptPath), filepath.Join(root, "config")} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write := func(path string, body []byte) {
				t.Helper()
				if err := os.WriteFile(path, body, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write(scriptPath, script)
			write(filepath.Join(root, "experiments", "lab-lock.sh"), lockScript)
			write(filepath.Join(bin, "docker"), []byte(pilotDockerStub))
			write(filepath.Join(bin, "caffeinate"), []byte(`#!/bin/bash
set -eu
[[ $1 == -is && $2 == -w && $3 =~ ^[0-9]+$ ]]
printf '%s\n' "$*" > "$CALL_LOG.awake"
exec /bin/sleep 60
`))
			write(filepath.Join(bin, "pmset"), []byte(`#!/bin/bash
set -eu
[[ "$*" == "-g log" ]]
[[ -z ${PMSET_FAIL:-} ]] || exit 23
printf '%s\n' 'PM ASL data store: /var/log/powermanagement' \
    "2026-11-30 16:40:23 +0700 Sleep                Entering Sleep state due to 'Clamshell Sleep'"
if [[ -n ${POWER_EVENT:-} ]]; then
    printf '%s\n' "2026-11-30 $POWER_EVENT +0700 Sleep Entering Sleep state due to 'Clamshell Sleep'"
fi
`))
			if strings.HasPrefix(tc.name, "sleep-") {
				write(filepath.Join(bin, "date"), []byte(`#!/bin/bash
set -eu
if [[ -f $CALL_LOG.pid ]]; then
    printf '%s\n' 2026-11-30T10:01:30Z
else
    printf '%s\n' 2026-11-30T10:00:00Z
fi
`))
			}
			// Exercise the native tee with tostop. A Bash wrapper can reset SIGTTOU.
			if tc.name != "terminal-tostop" {
				write(filepath.Join(bin, "tee"), []byte(`#!/bin/bash
set -e
/usr/bin/tee "$@"
if [[ -n ${EMPTY_K6_LOG:-} ]]; then : > "$1"; fi
[[ -z ${TEE_FAIL:-} ]]
`))
			}
			write(filepath.Join(bin, "curl"), []byte("#!/bin/bash\nprintf 'curl %s\\n' \"$*\" >> \"$CALL_LOG\"\nprintf '%s' \"${HTTP_CODE:-200}\"\n"))
			write(filepath.Join(bin, "sleep"), []byte("#!/bin/bash\nprintf 'sleep %s\\n' \"$*\" >> \"$CALL_LOG\"\n"))
			write(filepath.Join(root, "config", "proxy.compose.json"), []byte("{}"))
			write(filepath.Join(root, "config", "worker.json"), []byte("{}"))
			write(filepath.Join(bin, "go"), []byte(fixtureGo))
			write(filepath.Join(bin, "git"), []byte("#!/bin/bash\ncase $1 in rev-parse) printf '%040d\\n' 1;; status) :;; *) exit 1;; esac\n"))
			args := []string{tc.name}
			var extraEnv []string
			if tc.env != "" {
				extraEnv = append(extraEnv, tc.env)
			}
			switch tc.name {
			case "missing-name":
				args = nil
			case "extra-argument":
				args = append(args, "extra")
			case "invalid-name":
				args[0] = "../invalid"
			case "invalid-seed-hex", "invalid-seed-underscore", "invalid-seed-leading-zero", "invalid-seed-empty":
				extraEnv = append(extraEnv, "MIX=e04")
			case "custom-load":
				write(filepath.Join(root, "config", "custom proxy.json"), []byte("{}"))
				write(filepath.Join(root, "config", "custom worker.json"), []byte("{}"))
				extraEnv = append(extraEnv, "TARGET=http://worker2:8080", "MIX=e04", "SEED=0", "RATE=0200", "VUS=050", "WARMUP=60s", "DURATION=060s", "SCENARIO=Smoke.A-1",
					"PROXY_CONFIG=config/custom proxy.json", "WORKER_CONFIG=config/custom worker.json")
			case "legacy-driver-artifacts":
				extraEnv = append(extraEnv, "RATE=2050", "DURATION=70s", "SUCCESS_COUNT=10000")
			case "high-rate":
				extraEnv = append(extraEnv, "RATE=2480", "DURATION=180s", "HIGH_RATE=5580", "SCENARIO=E03")
			case "locked-project", "pilot-results-locked":
				if err := os.Mkdir(lock, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			resultsBase := raw
			csvBase := filepath.Join(root, "results")
			if strings.Contains(tc.env, "RESULTS=results/pilot") {
				resultsBase = filepath.Join(root, "results", "pilot")
				csvBase = resultsBase
			}
			runDir := filepath.Join(resultsBase, tc.name)
			csvPath := filepath.Join(csvBase, "runs.csv")
			var existingPath, original string
			switch tc.existing {
			case "folder":
				if err := os.Mkdir(runDir, 0o755); err != nil {
					t.Fatal(err)
				}
				existingPath, original = filepath.Join(runDir, "keep"), "keep"
			case "csv":
				existingPath = csvPath
				original = pilotCSVHeader + "\n" + tc.name + strings.Repeat(",keep", 24) + "\n"
			}
			if existingPath != "" {
				write(existingPath, []byte(original))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			launch := `export PILOT_PID=$$; exec "$@"`
			cmd := exec.CommandContext(ctx, "/bin/bash", append([]string{"-c", launch, "pilot-test", scriptPath}, args...)...)
			if tc.name == "terminal-tostop" {
				pty, err := exec.LookPath("script")
				if err != nil {
					t.Skip("script is required for the terminal tostop test")
				}
				launch = `printf '%s\n' "$$" > "$CALL_LOG.pilot"; stty -onlcr tostop && exec "$PILOT_SCRIPT" terminal-tostop`
				if runtime.GOOS == "darwin" {
					cmd = exec.CommandContext(ctx, pty, "-q", "/dev/null", "/bin/bash", "-c", launch)
				} else {
					cmd = exec.CommandContext(ctx, pty, "-q", "-e", "-c", launch, "/dev/null")
				}
				cmd.WaitDelay = time.Second
				cmd.Cancel = func() error {
					// script starts its own session. Reap the fixture's jobs if tee stops.
					if data, err := os.ReadFile(log + ".pilot"); err == nil {
						if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
							_ = exec.Command("pkill", "-KILL", "-P", strconv.Itoa(pid)).Run()
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					}
					return cmd.Process.Kill()
				}
				extraEnv = append(extraEnv, "PILOT_SCRIPT="+scriptPath)
			}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Dir = dir
			cmd.Env = append([]string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + filepath.Join(dir, "home"), "LABLOCK_TOOL=" + lockTool,
				"CALL_LOG=" + log, "RECORD_TOOL=" + recordTool, "PILOT_SIGNAL_STUB=" + signalStub,
				"RATE=200", "VUS=50", "DURATION=60s", "DOCKER_HOST=unix://" + filepath.Join(dir, "missing.sock"),
				fmt.Sprintf("K6_EXIT=%d", tc.k6Exit)}, extraEnv...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			if ctx.Err() != nil {
				t.Fatalf("pilot timed out: %v\nstdout:\n%s\nstderr:\n%s", ctx.Err(), output, &stderr)
			}
			exit := 0
			if err != nil {
				var status *exec.ExitError
				if !errors.As(err, &status) {
					t.Fatal(err)
				}
				exit = status.ExitCode()
			}
			if exit != tc.exit || !strings.Contains(stderr.String(), tc.diagnostic) {
				calls, _ := os.ReadFile(log)
				t.Fatalf("exit = %d, want %d with %q on stderr; stdout:\n%s\nstderr:\n%s\nlab calls:\n%s",
					exit, tc.exit, tc.diagnostic, output, &stderr, calls)
			}
			calls, err := os.ReadFile(log)
			if tc.exit == 2 || tc.name == "locked-project" || tc.name == "pilot-results-locked" {
				if !os.IsNotExist(err) {
					t.Fatalf("validation reached lab setup or curl: %s (%v)", calls, err)
				}
				if strings.Contains(tc.env, "MONITORING=") || strings.HasPrefix(tc.env, "FOREIGN_") {
					monitor, err := os.ReadFile(log + ".monitor")
					if err != nil || string(monitor) != "ps\n" {
						t.Fatalf("expected exactly one read-only monitoring check: %q (%v)", monitor, err)
					}
					if _, err := os.Stat(log + ".awake"); !os.IsNotExist(err) {
						t.Fatalf("caffeinate ran after monitoring refusal: %v", err)
					}
				} else if _, err := os.Stat(log + ".monitor"); !os.IsNotExist(err) {
					t.Fatalf("validation reached the monitoring check: %v", err)
				}
				if existingPath != "" {
					if got, err := os.ReadFile(existingPath); err != nil || string(got) != original {
						t.Fatalf("existing output changed: %q (%v)", got, err)
					}
				}
				if tc.name == "locked-project" || tc.name == "pilot-results-locked" {
					if info, err := os.Stat(lock); err != nil || !info.IsDir() || !strings.Contains(stderr.String(), tc.diagnostic+": "+lock) {
						t.Fatalf("expected existing lock directory %q on stderr and on disk: %v\n%s", lock, err, &stderr)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			trace := string(calls)
			if tc.name == "success" && !strings.Contains(stderr.String(), "worker1") {
				t.Errorf("expected a worker capture diagnostic, got %s", &stderr)
			}
			weak := "none"
			if strings.HasPrefix(tc.name, "weak-") {
				weak = strings.TrimPrefix(tc.name, "weak-")
			}
			override := "override=" + weak + "\n"
			if count := strings.Count(trace, override); count != strings.Count(trace, "override=") || count < 3 {
				t.Fatalf("expected every Compose command to use %q, got:\n%s", override, trace)
			}
			trace = strings.ReplaceAll(trace, override, "")
			if !strings.HasPrefix(trace, "--profile pilot down --remove-orphans\nup -d --build proxy worker1 worker2 worker3\n") ||
				!strings.HasSuffix(trace, "--profile pilot down --remove-orphans\n") {
				t.Fatalf("expected fresh setup and teardown:\n%s", trace)
			}
			if _, err := os.Stat(lock); !os.IsNotExist(err) {
				t.Fatalf("pilot lock leaked: %v", err)
			}
			if tc.name == "unready-proxy" || tc.name == "failed-build" {
				if tc.name == "unready-proxy" && (strings.Count(trace, "curl ") != 30 || strings.Count(trace, "sleep 1\n") != 29) {
					t.Errorf("expected 30 requests and 29 one-second waits:\n%s", trace)
				}
				if strings.Contains(trace, "--profile pilot run") {
					t.Fatalf("k6 started before the lab was ready:\n%s", trace)
				}
				if _, err := os.Stat(csvPath); !os.IsNotExist(err) {
					t.Errorf("expected no CSV record: %v", err)
				}
				return
			}
			if strings.Contains(tc.env, "LAUNCH_FAILED=") {
				if _, err := os.Stat(csvPath); !os.IsNotExist(err) {
					t.Errorf("expected no CSV record after failed launch: %v", err)
				}
				return
			}
			if awake, err := os.ReadFile(log + ".awake"); err != nil || !strings.HasPrefix(string(awake), "-is -w ") {
				t.Fatalf("missing caffeinate assertion for the pilot PID: %q (%v)", awake, err)
			}
			checkPilotEnv(t, runDir, tc.name, weak, trace, tc.k6Exit)
			checkPilotArtifacts(t, runDir, csvPath, tc.name, trace, string(output), tc.exit)
			if tc.name == "legacy-driver-artifacts" || tc.name == "sleep-warmup" {
				checkLegacyPilotReaders(t, runDir, tc.exit == 0)
			}
			if tc.name == "signal-during-teardown" {
				if got, err := os.ReadFile(log + ".down"); err != nil || string(got) != "removed\n" {
					t.Errorf("Compose down did not finish: %q (%v)", got, err)
				}
			}
			if pidData, err := os.ReadFile(log + ".pid"); err == nil {
				var pid int
				if _, err := fmt.Sscanf(string(pidData), "%d", &pid); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
					t.Errorf("k6 process %d still exists: %v", pid, err)
				}
			} else {
				t.Fatal(err)
			}
		})
	}
}

func checkLegacyPilotReaders(t *testing.T, runDir string, valid bool) {
	t.Helper()
	cmd := exec.Command("python3", "-B", "-c", `
from pathlib import Path
import sys

sys.path.insert(0, str(Path("experiments/analysis").resolve()))
import pb50
import pb51
import pb52

folder = Path(sys.argv[1])
valid = sys.argv[2] == "true"
run = dict(id=folder.name, stage="pilot", scenario="pf6", policy="rr", setting="off",
           seed=1, faults="", settings_config="config/proxy.compose.json",
           worker_config="config/worker.json", min_success=10000)
assert pb50.valid_folder(folder) == valid
evidence, record = pb52.read_attempt(run, folder)
assert evidence["valid"] == valid and (record is not None) == valid
if valid:
    run_id, path, data = pb51.load_valid_run(folder.parent, run, "fixture")
    assert run_id == folder.name and path == folder
    assert pb50.metrics_for(run, data, {})["successes"] == 10000
    assert pb51.measured_duration(data["summary"], "p(95)", "P95") == 2
else:
    try:
        pb51.load_valid_run(folder.parent, run, "fixture")
    except ValueError as error:
        assert "no valid run" in str(error)
    else:
        raise AssertionError("PB-51 accepted a run invalidated by sleep")
assert (folder / "k6_cpu.log").read_text() == "160.00%\n"
assert len((folder / "k6_cpu.log.times").read_text().splitlines()) == 1
`, runDir, strconv.FormatBool(valid))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("PB-50/51/52 readers on the pilot archive: %v\n%s", err, output)
	}
}

func TestPilotSignalStub(t *testing.T) {
	if os.Getenv("PILOT_RAISE_STUB_SIGNALS") != "yes" {
		t.Skip("invoked by the Docker stub")
	}
	pid, err := strconv.Atoi(os.Getenv("PILOT_PID"))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid pilot PID %d: %v", pid, err)
	}
	// Like Docker, opt in to delivery even when Bash inherited an ignored signal.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if err := syscall.Kill(-pid, sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-signals:
			os.Exit(128 + int(sig))
		case <-time.After(25 * time.Millisecond):
		}
	}
	os.Exit(0)
}

func TestPilotK6Script(t *testing.T) {
	script, err := os.ReadFile("experiments/k6/pilot.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"measured_successful_requests: ['count>=10000']",
		"scenario.name === 'measure' && scenario.iterationInTest === 0", "console.log('measure_start')",
		"new Trend('measured_success_duration', true)", "measured_success_duration: ['p(99)>=0']"} {
		if !strings.Contains(string(script), want) {
			t.Errorf("pilot.js is missing %q", want)
		}
	}
	if !regexp.MustCompile(`scenario.name === 'measure' && res.status === 200\)\s*\{\s*const tags = \{ class: endpoint.slice\(1\) \};\s*measuredSuccessfulRequests.add\(1, tags\);\s*measuredSuccessDuration.add\(res.timings.duration, tags\)`).Match(script) {
		t.Error("pilot.js must record durations for measured successes only")
	}
	if !regexp.MustCompile(`measure:\s*\{[^}]*startTime: __ENV\.WARMUP`).Match(script) {
		t.Error("pilot.js measure scenario must start after __ENV.WARMUP")
	}
}

func TestPilotK6ClassLatencyOffline(t *testing.T) {
	k6, err := exec.LookPath("k6")
	if err != nil {
		t.Skip("k6 is required for the offline summary fixture")
	}
	for _, mix := range []string{"light", "cpu", "io", "e04"} {
		t.Run(mix, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/light", "/cpu":
					w.WriteHeader(http.StatusOK)
				case "/io":
					if mix == "e04" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			summary := filepath.Join(t.TempDir(), "summary.json")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, k6, "run", "--quiet", "--no-usage-report", "--summary-export="+summary,
				"-e", "TARGET="+server.URL, "-e", "MIX="+mix, "-e", "SEED=1", "-e", "RATE=100", "-e", "VUS=10",
				"-e", "WARMUP=1s", "-e", "DURATION=1s", "-e", "MIN_SUCCESS=0", "experiments/k6/pilot.js")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("offline k6: %v\n%s", err, output)
			}
			data, err := os.ReadFile(summary)
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Metrics map[string]struct {
					Count float64 `json:"count"`
					Avg   float64 `json:"avg"`
					P95   float64 `json:"p(95)"`
				}
			}
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
			metrics := result.Metrics
			measured := metrics["http_reqs{scenario:measure}"].Count
			successes := metrics["measured_successful_requests"].Count
			if measured == 0 || metrics["http_reqs"].Count <= measured || successes > measured {
				t.Fatalf("warmup and measure attempts not separated: all=%v measured=%v successes=%v",
					metrics["http_reqs"], measured, successes)
			}
			var total float64
			for _, cls := range []string{"light", "cpu", "io"} {
				suffix := "{class:" + cls + "}"
				counter, ok := metrics["measured_successful_requests"+suffix]
				count := counter.Count
				hasSuccesses := cls == mix || mix == "e04" && cls != "io"
				if !ok || (count > 0) != hasSuccesses {
					t.Errorf("class %s count = %v (present %t), want positive %t", cls, count, ok, hasSuccesses)
				}
				if hasSuccesses {
					latency := metrics["measured_success_duration"+suffix]
					if latency.Avg <= 0 || latency.P95 <= 0 {
						t.Errorf("class %s latency missing from summary: %v", cls, latency)
					}
					measuredAvg := metrics["http_req_duration{scenario:measure}"].Avg
					if mix == cls && math.Abs(latency.Avg-measuredAvg) > 1e-9*math.Max(math.Abs(latency.Avg), math.Abs(measuredAvg)) {
						t.Errorf("class %s mean = %v, measured HTTP mean = %v",
							cls, latency.Avg, measuredAvg)
					}
				}
				total += count
			}
			if total != successes || (mix == "e04") != (successes < measured) {
				t.Errorf("class total = %v, measured successes = %v, attempts = %v", total, successes, measured)
			}
		})
	}
}

func checkPilotEnv(t *testing.T, runDir, name, weak, trace string, wantExit int) {
	t.Helper()
	k6Name := "cloudadapt-k6-" + name
	policy, seed, rate, vus, warmup, duration := "rr", "1", "200", "50", "30s", "60s"
	wantSeed, wantScenario := "1", "pilot"
	target, mix := "http://proxy:8080", "light"
	proxyConfig, workerConfig := "config/proxy.compose.json", "config/worker.json"
	minSuccess := "10000"
	wantRate, wantHighRate, highRateArg := 200, 0, ""
	switch name {
	case "light-hex-seed":
		seed, wantSeed = "0x2", `"0x2"`
	case "custom-load":
		policy, seed, rate, vus, warmup, duration = "quote\"\\\n\t\x01", "0", "0200", "050", "60s", "060s"
		wantSeed, wantScenario = "0", "Smoke.A-1"
		target, mix = "http://worker2:8080", "e04"
		proxyConfig, workerConfig = "config/custom proxy.json", "config/custom worker.json"
	case "min-success-zero":
		minSuccess = "0"
	case "legacy-driver-artifacts":
		rate, duration, wantRate = "2050", "70s", 2050
	case "high-rate":
		rate, duration, wantRate, wantHighRate, highRateArg = "2480", "180s", 2480, 5580, " -e HIGH_RATE=5580"
		wantScenario = "E03"
	}
	wantRun := "--profile pilot run -T --no-deps --name " + k6Name + " k6 run -e TARGET=" + target + " -e MIX=" + mix + " -e SEED=" + seed + " -e RATE=" + rate +
		" -e WARMUP=" + warmup + " -e DURATION=" + duration + " -e VUS=" + vus + " -e MIN_SUCCESS=" + minSuccess + highRateArg + " --log-format=raw --summary-export=/results/" + name + "/summary.json /scripts/pilot.js\n"
	if !strings.Contains(trace, wantRun) || !strings.Contains(trace, "seed="+seed+"\n") ||
		!strings.Contains(trace, "http://127.0.0.1:18080/light\n"+wantRun) {
		t.Fatalf("unexpected pilot invocation:\n%s", trace)
	}
	contents, err := os.ReadFile(filepath.Join(runDir, "env.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Name, Scenario string
		GitCommit      string `json:"git_commit"`
		ConfigHash     string `json:"config_hash"`
		StartedAt      string `json:"started_at"`
		EndedAt        string `json:"ended_at"`
		ExitCode       int    `json:"k6_exit_code"`
		Docker         struct {
			ServerVersion string `json:"server_version"`
			OS            string `json:"operating_system"`
			NCPU          int
			MemTotalBytes uint64 `json:"mem_total_bytes"`
		}
		Load struct {
			Policy, Warmup, Duration, Target, Weak, Mix string
			Seed                                        json.RawMessage
			Rate                                        int `json:"rate_per_s"`
			HighRate                                    int `json:"high_rate_per_s"`
			VUs                                         int
			MinSuccess                                  int `json:"min_success"`
			Faults                                      *string
			ProxyConfig                                 string `json:"proxy_config"`
			WorkerConfig                                string `json:"worker_config"`
		}
		Containers []struct {
			Name, Image, Status string
			CPUSet              string `json:"cpuset_cpus"`
			NanoCPUs            int64  `json:"nano_cpus"`
			CPUQuota            int64  `json:"cpu_quota"`
			CPUPeriod           int64  `json:"cpu_period"`
		}
	}
	decoder := json.NewDecoder(strings.NewReader(string(contents)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || !json.Valid(contents) {
		t.Fatalf("invalid environment JSON: %v\n%s", err, contents)
	}
	if _, err := time.Parse(time.RFC3339, manifest.StartedAt); err != nil || !strings.HasSuffix(manifest.StartedAt, "Z") ||
		manifest.Name != name || manifest.ExitCode != wantExit || manifest.Scenario != wantScenario ||
		manifest.GitCommit != fmt.Sprintf("%040d", 1) || len(manifest.ConfigHash) != 64 {
		t.Errorf("invalid run identity or exit code:\n%s", contents)
	}
	if _, err := time.Parse(time.RFC3339, manifest.EndedAt); err != nil || manifest.EndedAt < manifest.StartedAt {
		t.Errorf("invalid run end: %q", manifest.EndedAt)
	}
	if docker := manifest.Docker; docker.ServerVersion != "stub-version" || docker.OS != "Stub \"Docker\"" ||
		docker.NCPU != 8 || docker.MemTotalBytes != 8589934592 {
		t.Errorf("unexpected Docker metadata: %+v", docker)
	}
	minSuccessValue := 10000
	if name == "min-success-zero" {
		minSuccessValue = 0
	}
	if load := manifest.Load; load.Policy != policy || string(load.Seed) != wantSeed || load.MinSuccess != minSuccessValue ||
		load.Target != target || load.Weak != weak || load.Mix != mix || load.Rate != wantRate || load.HighRate != wantHighRate || strings.Contains(string(contents), "high_rate_per_s") != (wantHighRate != 0) || load.Warmup != warmup || load.Duration != duration || load.VUs != 50 ||
		load.Faults == nil || *load.Faults != "" || load.ProxyConfig != proxyConfig || load.WorkerConfig != workerConfig {
		t.Errorf("unexpected load metadata: %+v", load)
	}
	wantCPU := map[string]string{"proxy": "2", "worker1": "3", "worker2": "4", "worker3": "5", k6Name: "0,1"}
	if name == "missing-cpuset" {
		wantCPU["worker2"] = ""
	}
	if name == "missing-worker" || name == "uninspectable-worker" {
		delete(wantCPU, "worker2")
	}
	for _, container := range manifest.Containers {
		service := container.Name
		if strings.HasPrefix(service, "cloudadapt-") && strings.HasSuffix(service, "-1") {
			service = strings.TrimSuffix(strings.TrimPrefix(service, "cloudadapt-"), "-1")
		}
		cpus, exists := wantCPU[service]
		wantStatus := "running"
		if container.Name == k6Name || (service == "worker2" && strings.HasPrefix(name, "stopped-worker-")) {
			wantStatus = "exited"
		}
		if !exists || container.CPUSet != cpus || container.Image != "stub:"+service || container.Status != wantStatus || container.CPUPeriod != 100000 {
			t.Errorf("unexpected container: %+v", container)
		}
		delete(wantCPU, service)
	}
	if len(wantCPU) != 0 {
		t.Errorf("missing containers: %v", wantCPU)
	}
}

const pilotCSVHeader = "run_id,utc_start,location,scenario,seed,policy,ingress,cpu_limits,offered_rps,attempts,successes,dropped,p50_ms,p95_ms,p99_ms,cpu_sd,fallback_rate,credits_min,detection_s,repair_s,cost_usd,run_valid,invalid_reason,git_commit,config_hash"

func checkPilotArtifacts(t *testing.T, runDir, csvPath, name, trace, output string, exit int) {
	t.Helper()
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	var workers map[string]map[string]any
	if err := json.Unmarshal([]byte(read(filepath.Join(runDir, "workers.json"))), &workers); err != nil || len(workers) != 3 {
		t.Fatalf("unexpected workers.json: %v, %v", workers, err)
	}
	for _, name := range []string{"worker1", "worker2", "worker3"} {
		fields := workers[name]
		for _, field := range []string{"periods", "throttled_periods", "throttled_time"} {
			if fields[field] != "unavailable" {
				t.Errorf("%s %s = %v, want unavailable", name, field, fields[field])
			}
		}
		if _, ok := fields["gomaxprocs"]; !ok || len(fields) != 4 {
			t.Errorf("unexpected %s fields: %v", name, fields)
		}
	}
	rows, err := csv.NewReader(strings.NewReader(read(csvPath))).ReadAll()
	if err != nil || len(rows) != 2 || len(rows[1]) != 25 || rows[1][0] != name {
		t.Fatalf("unexpected CSV: %v, %q", err, rows)
	}
	if rows[1][21] != fmt.Sprint(exit == 0) {
		t.Errorf("unexpected validity, row: %q", rows[1])
	}
	k6Output := "warmup\nmeasure_start\n"
	wantSamples, wantStats, wantPeak := "160.00%\n", 2, any(160.0)
	if name == "group-interrupted-term" {
		k6Output += "summary flushed after docker kill\n"
	}
	if name == "measure-never-started" {
		k6Output, wantSamples, wantStats, wantPeak = "warmup\n", "", 0, "unavailable"
		for _, field := range rows[1][9:15] {
			if field != "unavailable" {
				t.Errorf("measure never started, got measured fields %q", rows[1][9:15])
				break
			}
		}
	}
	if name == "inspect-failed" {
		wantStats = 1
	}
	k6Log := k6Output
	if name == "empty-k6-log" {
		k6Log = ""
	}
	if got := read(filepath.Join(runDir, "k6.log")); got != k6Log || !strings.Contains(output, k6Output) {
		t.Errorf("console log = %q, output = %q", got, output)
	}
	summaryPath := filepath.Join(runDir, "summary.json")
	if got := read(summaryPath); !json.Valid([]byte(got)) {
		t.Errorf("invalid summary: %s", got)
	}
	if info, err := os.Stat(summaryPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm()&0o022 != 0 {
		t.Errorf("summary remains writable by other users: %v", info.Mode())
	}
	serviceOutput := "lab event\n" + pilotReadyLog + "\n"
	switch name {
	case "empty-services-log":
		serviceOutput = ""
	case "missing-readiness-event":
		serviceOutput = "lab event\n"
	}
	if got := read(filepath.Join(runDir, "services.log")); got != serviceOutput ||
		!strings.Contains(trace, "logs --no-color --timestamps proxy worker1 worker2 worker3\n") {
		t.Errorf("event log = %q; trace:\n%s", got, trace)
	}
	var result struct {
		Samples      int            `json:"generator_cpu_samples"`
		Peak         any            `json:"generator_cpu_peak_pct"`
		Dropped      any            `json:"dropped_share"`
		Valid        bool           `json:"run_valid"`
		Reasons      []string       `json:"invalid_reasons"`
		ClassLatency map[string]any `json:"class_latency"`
		WorkerCPU    map[string]any `json:"worker_cpu_cores"`
	}
	data := read(filepath.Join(runDir, "checks.json"))
	if err := json.Unmarshal([]byte(data), &result); err != nil || result.Samples != strings.Count(wantSamples, "\n") ||
		result.Peak != wantPeak || result.Valid != (exit == 0) || (name == "measure-never-started" && result.Dropped != "unavailable") {
		t.Errorf("unexpected checks: %v, %s", err, data)
	}
	if name == "success" {
		light, ok := result.ClassLatency["light"].(map[string]any)
		if !ok || light["count"] != 100.0 || light["mean_ms"] != 1.5 ||
			light["p50_ms"] != 1.0 || light["p95_ms"] != 2.0 || light["p99_ms"] != 3.0 ||
			result.ClassLatency["cpu"] != "unavailable" || result.ClassLatency["io"] != "unavailable" {
			t.Errorf("unexpected class latency in checks: %v", result.ClassLatency)
		}
		for _, name := range []string{"worker1", "worker2", "worker3"} {
			if result.WorkerCPU[name] != "unavailable" {
				t.Errorf("expected missing %s CPU capture, got %v", name, result.WorkerCPU[name])
			}
		}
	}
	if got := read(filepath.Join(runDir, "k6_cpu.log")); got != wantSamples ||
		strings.Count(trace, "stats measure\n") != wantStats || strings.Contains(trace, "stats warmup") {
		t.Errorf("sample log = %q; trace:\n%s", got, trace)
	}
	wantReason := "not_applicable"
	switch {
	case strings.HasPrefix(name, "interrupted-"):
		wantReason = "interrupted by SIG" + strings.ToUpper(strings.TrimPrefix(name, "interrupted-"))
	case name == "group-interrupted-term":
		wantReason = "interrupted by SIGTERM"
	case name == "measure-never-started":
		wantReason = "measured phase never started"
	case name == "capture-failed", name == "tee-failed":
		wantReason = "run capture failed"
	case name == "empty-k6-log":
		wantReason = "k6.log missing, empty, or unreadable"
	case name == "empty-services-log":
		wantReason = "services.log missing or empty"
	case name == "missing-readiness-event":
		wantReason = "proxy log has no readiness_changed event"
	case name == "stats-failed", name == "inspect-failed":
		wantReason = "CPU sampling failed"
	case name == "unreadable-pmset":
		wantReason = "sleep check unavailable: could not read pmset -g log"
	case strings.HasPrefix(name, "sleep-"):
		wantReason = "system entered sleep"
	case strings.HasPrefix(name, "stopped-worker"), name == "missing-worker", name == "uninspectable-worker", name == "missing-cpuset":
		wantReason = "lab check failed"
	case name == "k6-threshold-failed":
		wantReason = "k6 exit code 99"
	}
	if !strings.Contains(rows[1][22], wantReason) {
		t.Errorf("reason = %q, want %q", rows[1][22], wantReason)
	}
}

const pilotReadyLog = `proxy-1 | 2026-12-03T00:00:00Z {"event":"readiness_changed","time":"2026-12-03T00:00:00Z","backend":"worker1","ready":true,"cause":"probe_success","since_start_ms":2000}`

const pilotDockerStub = `#!/bin/bash
set -eu
terminal_signals() {
    PILOT_RAISE_STUB_SIGNALS=yes GORACE=atexit_sleep_ms=0 "$PILOT_SIGNAL_STUB" -test.run='^TestPilotSignalStub$'
}
case "$1" in
    ps)
        [[ $2 == --format && $3 == *'{{.Image}}'* && $# == 3 ]]
        printf 'ps\n' >> "$CALL_LOG.monitor"
        if [[ -n ${FOREIGN_PROMETHEUS:-} ]]; then printf 'prom/prometheus:v3.16.0\n'; fi
        if [[ -n ${FOREIGN_IMAGE:-} ]]; then printf '%s\n' "$FOREIGN_IMAGE"; fi
        case ${MONITORING:-} in
            prometheus|grafana) printf 'custom-image %s\n' "$MONITORING" ;;
            error) exit 76 ;;
        esac
        ;;
    compose)
        [[ $2 == -f && $3 == */deploy/compose.yaml ]]
        root=${3%/deploy/compose.yaml}
		case ${CLOUDADAPT_PILOT_RESULTS_DIR:-../results/raw} in
		    ../results/pilot) raw=$root/results/pilot ;;
		    *) raw=$root/results/raw ;;
		esac
        shift 3
        override=none
        if [[ $1 == -f ]]; then
            [[ $2 == "$root"/deploy/weak-a.yaml ]]
            override=${2##*/weak-}
            override=${override%.yaml}
            shift 2
        fi
        [[ $1 == --project-name && $2 == cloudadapt ]]
        shift 2
        printf 'override=%s\n%s\n' "$override" "$*" >> "$CALL_LOG"
        case "$1" in
            up) [[ -n $POLICY ]]; printf 'seed=%s\n' "$SEED" >> "$CALL_LOG"; exit "${UP_EXIT:-0}" ;;
            ps)
                if [[ $2 == -a ]]; then
                    shift
                elif [[ $3 == "${STOPPED_SERVICE:-}" ]]; then
                    exit 0
                fi
                [[ $2 == -q ]]
                if [[ $3 != "${MISSING_SERVICE:-}" ]]; then printf 'id-%s\n' "$3"; fi
                ;;
            --profile)
                if [[ $3 == run ]]; then
                    [[ $4 == -T && $6 == --name ]]
                    if [[ -n ${LAUNCH_FAILED:-} ]]; then
                        printf 'docker: failed to start k6\n' >&2
                        exit "$K6_EXIT"
                    fi
                    printf '%s\n' "$$" > "$CALL_LOG.pid"
                    for arg in "$@"; do
                        if [[ $arg == --summary-export=/results/* ]]; then
                            out=$raw/${arg#--summary-export=/results/}
                        fi
                    done
                    [[ $(ls -ld "$out" | cut -c9) == w ]]
                    printf 'warmup\n'
                    if [[ -n ${SKIP_MEASURE:-} ]]; then
                        printf '%s\n' '{"metrics":{"http_reqs{scenario:measure}":{"count":0},"measured_successful_requests":{"count":0},"dropped_iterations{scenario:measure}":{"count":0}}}' > "$out"
                        exit 0
                    fi
                    successes=${SUCCESS_COUNT:-100}
                    printf '{"metrics":{"http_reqs{scenario:measure}":{"count":%d},"measured_successful_requests":{"count":%d},"dropped_iterations{scenario:measure}":{"count":0},"measured_success_duration":{"p(50)":1,"p(95)":2,"p(99)":3},"measured_successful_requests{class:light}":{"count":%d},"measured_successful_requests{class:cpu}":{"count":0},"measured_successful_requests{class:io}":{"count":0},"measured_success_duration{class:light}":{"avg":1.5,"p(50)":1,"p(95)":2,"p(99)":3}}}\n' "$successes" "$successes" "$successes" > "$out"
                    /bin/sleep 0.25
                    touch "$CALL_LOG.measure"
                    printf 'measure_start\n' >&2
                    until [[ -f $CALL_LOG.stopped ]]; do /bin/sleep 0.02; done
                    if [[ -f $CALL_LOG.sampler ]]; then /bin/sleep 0.25; fi
                    if [[ -n ${GROUP_SIGNAL:-} ]]; then
                        trap 'printf "compose received the group signal\n"; exit 42' TERM
                        group=$(ps -o pgid= -p "$PPID" | tr -d ' ')
                        kill -s "$GROUP_SIGNAL" -- "-$group"
                        until [[ -f $CALL_LOG.killed ]]; do /bin/sleep 0.02; done
                        printf 'summary flushed after docker kill\n'
                    fi
                    if [[ -n ${SIGNAL:-} ]]; then
                        kill -s "$SIGNAL" "$PPID"
                        until [[ -f $CALL_LOG.killed ]]; do /bin/sleep 0.02; done
                    fi
                    exit "${K6_EXIT:-0}"
                fi
                if [[ $3 == down && ${SIGNAL_PHASE:-} == teardown && -f $CALL_LOG.pid ]]; then
                    terminal_signals
                    printf 'removed\n' > "$CALL_LOG.down"
                fi
                ;;
            logs)
                if [[ ${SIGNAL_PHASE:-} == capture ]]; then
                    printf 'lab '
                    terminal_signals
                    printf 'event\n'
                elif [[ -z ${EMPTY_LOGS:-} ]]; then
                    printf 'lab event\n'
                fi
                if [[ -z ${EMPTY_LOGS:-} && -z ${NO_READY_EVENT:-} ]]; then
                    printf '%s\n' '` + pilotReadyLog + `'
                fi
                [[ -z ${LOGS_FAIL:-} ]]
                ;;
            down) ;;
            *) exit 70 ;;
        esac
        ;;
    info)
        [[ $2 == --format && $3 == *'.ServerVersion'*'.OperatingSystem'*'.NCPU'*'.MemTotal'* ]]
        if [[ ${SIGNAL_PHASE:-} == metadata ]]; then terminal_signals; fi
        printf '%s\n' '{"server_version":"stub-version","operating_system":"Stub \"Docker\"","ncpu":8,"mem_total_bytes":8589934592}'
        ;;
    kill)
        [[ $2 == --signal ]]
        if [[ -n ${GROUP_SIGNAL:-} ]]; then terminal_signals; fi
        touch "$CALL_LOG.killed"
        ;;
    stats)
        [[ $2 == --no-stream && $3 == --format && $4 == '{{.CPUPerc}}' ]]
        if [[ ! -f $CALL_LOG.measure ]]; then
            printf 'stats warmup\n' >> "$CALL_LOG"
            exit 72
        fi
        printf 'stats measure\n' >> "$CALL_LOG"
        if [[ ! -f $CALL_LOG.first ]]; then
            touch "$CALL_LOG.first"
            printf '160.00%%\n'
        else
            if [[ -n ${STATS_FAIL:-} ]]; then
                printf '%s\n' "$PPID" > "$CALL_LOG.sampler"
                touch "$CALL_LOG.stopped"
                exit 73
            fi
            touch "$CALL_LOG.stopped"
            printf '190.00%%\n'
        fi
        ;;
    inspect)
        if [[ $2 == --format && $3 == '{{.State.Running}}' ]]; then
            if [[ -n ${INSPECT_FAIL:-} && -f $CALL_LOG.first ]]; then
                if [[ -f $CALL_LOG.inspected ]]; then
                    printf '%s\n' "$PPID" > "$CALL_LOG.sampler"
                    touch "$CALL_LOG.stopped"
                    exit 74
                fi
                touch "$CALL_LOG.inspected"
            fi
            if [[ -f $CALL_LOG.stopped ]]; then printf 'false\n'; else printf 'true\n'; fi
            exit 0
        fi
        [[ $2 == --format && $3 == *'.Name'*'.Config.Image'*'"status":{{json .State.Status}},'*'.HostConfig.CpusetCpus'* ]] || exit 71
        name=${4#id-}
        [[ $name != "${UNINSPECTABLE_SERVICE:-}" ]] || exit 71
        case "$4" in
            id-proxy) cpu=2 ;;
            id-worker1) cpu=3 ;;
            id-worker2) cpu=4 ;;
            id-worker3) cpu=5 ;;
            cloudadapt-k6-*) cpu=0,1 ;;
            *) exit 71 ;;
        esac
        if [[ $name == "${NO_CPUSET:-}" ]]; then cpu=; fi
        status=running
        if [[ $name == "${STOPPED_SERVICE:-}" || $name == cloudadapt-k6-* ]]; then status=exited; fi
        container=$name
        if [[ $4 == id-* ]]; then container=cloudadapt-$name-1; fi
        if [[ $name == cloudadapt-k6-* && -n ${LAUNCH_FAILED:-} ]]; then
            if [[ $LAUNCH_FAILED == missing ]]; then
                printf 'Error: No such object: %s\n' "$name" >&2
                exit 1
            fi
            status=created
        fi
        printf '{"name":"%s","image":"stub:%s","status":"%s","cpuset_cpus":"%s","nano_cpus":0,"cpu_quota":0,"cpu_period":100000}\n' "$container" "$name" "$status" "$cpu"
        ;;
    *) exit 72 ;;
esac
`
