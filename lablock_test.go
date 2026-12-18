package repo_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

var (
	rustToolsOnce sync.Once
	rustToolsDir  string
	rustToolsErr  error
)

func ensureRustToolsDir(t *testing.T) string {
	t.Helper()
	rustToolsOnce.Do(func() {
		dir, err := filepath.Abs(filepath.Join("rust", "target", "release"))
		if err != nil {
			rustToolsErr = err
			return
		}
		needed := []string{"pb24", "pb25", "pb26", "pb27", "pb28", "pb29", "pb50", "pb51", "pb52", "cloudadapt-util"}
		missing := false
		for _, bin := range needed {
			if _, err := os.Stat(filepath.Join(dir, bin)); err != nil {
				missing = true
				break
			}
		}
		if missing {
			args := []string{"build", "--release", "--manifest-path", filepath.Join("rust", "Cargo.toml")}
			for _, bin := range needed {
				args = append(args, "--bin", bin)
			}
			if out, err := exec.Command("cargo", args...).CombinedOutput(); err != nil {
				rustToolsErr = fmt.Errorf("build rust tools: %w\n%s", err, out)
				return
			}
		}
		rustToolsDir = dir
	})
	if rustToolsErr != nil {
		t.Fatal(rustToolsErr)
	}
	return rustToolsDir
}

func buildLabTestTool(t *testing.T, target string) string {
	t.Helper()
	tool := filepath.Join(t.TempDir(), filepath.Base(target))
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", tool, target).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", target, err, out)
	}
	return tool
}

const fixtureGo = `#!/bin/bash
set -eu
if [[ $1 == test && -n ${LABLOCK_INTEGRATION_TEST:-} ]]; then
    [[ "$*" == "test -tags integration -count=1 -run TestStoppedWorkerExcluded -v ." ]] || exit 71
    exec "$LABLOCK_INTEGRATION_TEST" -test.run='^TestStoppedWorkerExcluded$' -test.v
fi
[[ $1 == build && $2 == -o ]]
case $4 in
    ./cmd/lablock) cp "$LABLOCK_TOOL" "$3"; chmod +x "$3" ;;
    ./cmd/runrecord) cp "$RECORD_TOOL" "$3" ;;
    *) exit 71 ;;
esac
`

func writeLabFixture(t *testing.T, name string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, body, 0o755); err != nil {
		t.Fatal(err)
	}
}

type labFixture struct {
	root, home, tool, calls string
	env                     []string
}

func newLabFixture(t *testing.T, tool string) labFixture {
	t.Helper()
	dir := t.TempDir()
	f := labFixture{
		root: filepath.Join(dir, "fixture repo"), home: filepath.Join(dir, "home"),
		tool: tool, calls: filepath.Join(dir, "calls"),
	}
	bin := filepath.Join(dir, "bin")
	pilot := filepath.Join(bin, "pilot")
	writeLabFixture(t, filepath.Join(bin, "go"), []byte(fixtureGo))
	writeLabFixture(t, filepath.Join(bin, "docker"), []byte("#!/bin/bash\nprintf '%s\\n' \"$*\" >> \"$CALL_LOG\"\nexit 71\n"))
	writeLabFixture(t, pilot, []byte("#!/bin/bash\nprintf 'pilot\\n' >> \"$CALL_LOG\"\nexit 71\n"))
	probe := filepath.Join(bin, "host-probe")
	writeLabFixture(t, probe, []byte("#!/bin/bash\n echo '{\"ac_power\": true, \"load1\": 0}'\n"))
	f.env = append(os.Environ(),
		"HOME="+f.home, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"LABLOCK_TOOL="+tool, "CALL_LOG="+f.calls, "PILOT_COMMAND="+pilot, "HOST_PROBE="+probe,
		"DOCKER_HOST=unix://"+filepath.Join(dir, "no-docker.sock"),
		"CLOUDADAPT_TOOLS_DIR="+ensureRustToolsDir(t),
		"RATE=1", "VUS=1", "DURATION=1s", "MIN_SUCCESS=0", "CLOUDADAPT_LAB_LOCK_PID=")
	for _, file := range []string{
		"Makefile", "experiments/pilot.sh", "experiments/benchmark.sh", "experiments/climb.sh",
		"experiments/lab-lock.sh",
	} {
		writeLabFixture(t, filepath.Join(f.root, file), mustRead(t, file))
	}
	return f
}

func (f labFixture) command(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := contextWithTimeout(t)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = f.root, f.env
	return cmd
}

func (f labFixture) hold(t *testing.T) {
	t.Helper()
	cmd := exec.Command(f.tool, "exec", "other checkout campaign", "--", "/bin/sh", "-c", "echo held; read -r line")
	cmd.Dir, cmd.Env = filepath.Dir(f.root), f.env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if ready, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || ready != "held\n" {
		t.Fatalf("holder readiness = %q, %v", ready, err)
	}
}

func TestLabLockEntryPointIsolation(t *testing.T) {
	tool := buildLabTestTool(t, "./cmd/lablock")
	toolsDir := ensureRustToolsDir(t)
	for _, tc := range []struct {
		name, command string
		args          []string
	}{
		{"pilot", "/bin/bash", []string{"experiments/pilot.sh", "isolation"}},
		{"benchmark", "/bin/bash", []string{"experiments/benchmark.sh", "isolation"}},
		{"climb", "/bin/bash", []string{"experiments/climb.sh", "isolation", "three"}},
		{"make lab", "make", []string{"lab"}},
		{"make lab-down", "make", []string{"lab-down"}},
		{"make test-integration", "make", []string{"test-integration"}},
		{"lablock helper", tool, []string{"exec", "blocked run", "--", "/bin/true"}},
		{"pb24 run", filepath.Join(toolsDir, "pb24"), []string{"run", "idle"}},
		{"pb24 climb", filepath.Join(toolsDir, "pb24"), []string{"climb", "case", "--mix", "light", "--target", "pool", "--weak", "none", "--vus", "1", "--proxy-config", "config/proxy.compose.json"}},
		{"pb25 run", filepath.Join(toolsDir, "pb25"), []string{"run", "isolation"}},
		{"pb26 run", filepath.Join(toolsDir, "pb26"), []string{"run", "isolation"}},
		{"pb27 run", filepath.Join(toolsDir, "pb27"), []string{"run", "isolation"}},
		{"pb28 run", filepath.Join(toolsDir, "pb28"), []string{"run", "isolation"}},
		{"pb29 run", filepath.Join(toolsDir, "pb29"), []string{"run", "isolation"}},
		{"pb50 run", filepath.Join(toolsDir, "pb50"), []string{"run", "screening"}},
		{"pb51 run", filepath.Join(toolsDir, "pb51"), []string{"run", "pilot"}},
		{"pb52 run", filepath.Join(toolsDir, "pb52"), []string{"run", "integrated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLabFixture(t, tool)
			if tc.name == "pb25 run" || tc.name == "pb26 run" || tc.name == "pb27 run" || tc.name == "pb28 run" || tc.name == "pb29 run" {
				f.env = append(f.env, "PB25_TEST_FAKES=1")
			}
			if tc.name == "make test-integration" {
				binary := filepath.Join(t.TempDir(), "integration.test")
				build := exec.CommandContext(t.Context(), "go", "test", "-c", "-tags", "integration", "-o", binary, ".")
				if out, err := build.CombinedOutput(); err != nil {
					t.Fatalf("build tagged integration test: %v\n%s", err, out)
				}
				f.env = append(f.env, "LABLOCK_INTEGRATION_TEST="+binary)
			}
			f.hold(t)
			output, err := f.command(t, tc.command, tc.args...).CombinedOutput()
			if err == nil || !strings.Contains(string(output), "other checkout campaign") {
				t.Errorf("exit = %v, want lock conflict naming holder\n%s", err, output)
			}
			for _, path := range []string{f.calls, filepath.Join(f.root, "results")} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unexpected side effect at %s: %v", path, err)
				}
			}
		})
	}
}

func TestPB24DryRunIsolation(t *testing.T) {
	f := newLabFixture(t, buildLabTestTool(t, "./cmd/lablock"))
	f.env = append(f.env, "PB25_TEST_FAKES=1")
	toolsDir := ensureRustToolsDir(t)
	pb24 := filepath.Join(toolsDir, "pb24")
	f.hold(t)
	for _, tc := range []struct {
		name, bin string
		args      []string
	}{
		{"pb24 run", pb24, []string{"run", "idle", "--dry-run"}},
		{"pb24 climb", pb24, []string{"climb", "case", "--mix", "light", "--target", "pool", "--weak", "none", "--vus", "1", "--proxy-config", "config/proxy.compose.json", "--dry-run"}},
		{"pb25 run", filepath.Join(toolsDir, "pb25"), []string{"run", "demo", "--dry-run"}},
		{"pb26 run", filepath.Join(toolsDir, "pb26"), []string{"run", "demo", "--dry-run"}},
		{"pb27 run", filepath.Join(toolsDir, "pb27"), []string{"run", "demo", "--dry-run"}},
		{"pb28 run", filepath.Join(toolsDir, "pb28"), []string{"run", "demo", "--dry-run"}},
		{"pb29 run", filepath.Join(toolsDir, "pb29"), []string{"run", "demo", "--dry-run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if out, err := f.command(t, tc.bin, tc.args...).CombinedOutput(); err != nil {
				t.Fatalf("dry run needs no lock: %v\n%s", err, out)
			}
		})
	}
}

func TestLabLockCampaignIsolationNested(t *testing.T) {
	tool := buildLabTestTool(t, "./cmd/lablock")
	util := filepath.Join(ensureRustToolsDir(t), "cloudadapt-util")
	for _, name := range []string{"pb51", "pb52"} {
		t.Run(name, func(t *testing.T) {
			f := newLabFixture(t, tool)
			pilot := filepath.Join(f.root, "experiments", "pilot-stub.sh")
			writeLabFixture(t, pilot, []byte(`#!/bin/bash
set -eu
source experiments/lab-lock.sh
hold_lab pilot "$0" "$@"
grep -q '"Kind":"outer campaign"' "$HOME/.cloudadapt/lab.lock"
printf '%s\n' "$SCENARIO" > "$CALL_LOG"
`))
			f.env = append(f.env, "PILOT_COMMAND=experiments/pilot-stub.sh")
			output, err := f.command(t, tool, "exec", "outer campaign", "--", util, "nested-campaign", name).CombinedOutput()
			if err != nil {
				t.Fatalf("nested campaign: %v\n%s", err, output)
			}
			if calls, err := os.ReadFile(f.calls); err != nil || !strings.HasPrefix(string(calls), name+"-") {
				t.Fatalf("nested pilot got scenario %q, %v", calls, err)
			}
		})
	}
}

func TestLabLockIntegrationIsolation(t *testing.T) {
	tool := buildLabTestTool(t, "./cmd/lablock")
	binary := filepath.Join(t.TempDir(), "integration.test")
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-tags", "integration", "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tagged integration test: %v\n%s", err, out)
	}
	t.Run("held", func(t *testing.T) {
		f := newLabFixture(t, tool)
		f.hold(t)
		out, err := f.command(t, binary, "-test.run=^TestStoppedWorkerExcluded$").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "other checkout campaign") {
			t.Errorf("integration = %v, want holder diagnostic\n%s", err, out)
		}
		if _, err := os.Stat(f.calls); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("integration called Docker while lock was held: %v", err)
		}
	})
	t.Run("monitoring", func(t *testing.T) {
		f := newLabFixture(t, tool)
		docker := filepath.Join(filepath.Dir(f.root), "bin", "docker")
		writeLabFixture(t, docker, []byte(`#!/bin/bash
printf '%s\n' "$1" >> "$CALL_LOG"
[[ $1 == ps ]] || exit 71
printf '%s\n' 'custom-image grafana'
`))
		out, err := f.command(t, binary, "-test.run=^TestStoppedWorkerExcluded$").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "grafana") || string(mustRead(t, f.calls)) != "ps\n" {
			t.Errorf("integration = %v, want monitoring refusal before Compose\n%s", err, out)
		}
	})
	t.Run("compose inherits lock", func(t *testing.T) {
		f := newLabFixture(t, tool)
		util := strings.ReplaceAll(filepath.Join(ensureRustToolsDir(t), "cloudadapt-util"), "'", "'\"'\"'")
		docker := filepath.Join(filepath.Dir(f.root), "bin", "docker")
		writeLabFixture(t, docker, []byte(fmt.Sprintf(`#!/bin/bash
set -eu
if [[ $1 == ps ]]; then exit 0; fi
[[ $1 == compose && $4 == up ]]
'%s' verify-fd 3 "$HOME/.cloudadapt/lab.lock"
echo 'fake compose received the lock' >&2
exit 71
`, util)))
		out, err := f.command(t, binary, "-test.run=^TestStoppedWorkerExcluded$").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "fake compose received the lock") {
			t.Errorf("integration = %v, want Compose to inherit lock\n%s", err, out)
		}
	})
}

func TestPilotIsolationKilledWhileK6Runs(t *testing.T) {
	f := newLabFixture(t, buildLabTestTool(t, "./cmd/lablock"))
	bin := filepath.Join(filepath.Dir(f.root), "bin")
	for name, body := range map[string]string{
		"curl":       "printf 200",
		"caffeinate": "exec /bin/sleep 60",
		"git":        "case $1 in rev-parse) printf '%040d\\n' 1;; status) :;; *) exit 1;; esac",
		"docker": `case $1 in
    ps) exit 0 ;;
    compose)
        if [[ $8 == run ]]; then
            : > "$K6_READY"
            until [[ -f $K6_RELEASE ]]; do /bin/sleep 0.02; done
        fi ;;
    *) exit 1 ;;
esac`,
	} {
		writeLabFixture(t, filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"))
	}
	for _, file := range []string{"proxy.compose.json", "worker.json"} {
		writeLabFixture(t, filepath.Join(f.root, "config", file), []byte("{}"))
	}
	ready, release := filepath.Join(f.root, "ready"), filepath.Join(f.root, "release")
	// Keep the fixture's commands in the pilot's process group so cleanup can
	// kill the whole tree even after SIGKILL prevents the pilot's EXIT trap.
	record := filepath.Join(bin, "runrecord")
	writeLabFixture(t, record, []byte(`#!/bin/bash
if [[ $1 == exec ]]; then
    shift
    exec "$@"
fi
exec "$RECORD_BINARY" "$@"
`))
	f.env = append(f.env, "RECORD_TOOL="+record, "RECORD_BINARY="+buildLabTestTool(t, "./cmd/runrecord"),
		"K6_READY="+ready, "K6_RELEASE="+release)
	pilot := f.command(t, "/bin/bash", "experiments/pilot.sh", "killed")
	pilot.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	log, err := os.Create(filepath.Join(f.root, "pilot-output"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	pilot.Stdout, pilot.Stderr = log, log
	if err := pilot.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-pilot.Process.Pid, syscall.SIGKILL)
		_ = pilot.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatalf("fake k6 did not start: %v\n%s", err, mustRead(t, log.Name()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := pilot.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = pilot.Wait()
	path := filepath.Join(f.home, ".cloudadapt", "lab.lock")
	file, err := lablock.Acquire(path, lablock.Info{Kind: "incoming"})
	if file != nil {
		_ = file.Close()
	}
	var held *lablock.HeldError
	if !errors.As(err, &held) || held.Holder.Kind != "pilot" {
		t.Fatalf("lab lock while orphaned k6 runs = %v", err)
	}
	writeLabFixture(t, release, nil)
	deadline = time.Now().Add(2 * time.Second)
	for {
		file, err := lablock.Acquire(path, lablock.Info{Kind: "incoming"})
		if err == nil {
			_ = file.Close()
			break
		}
		if !errors.As(err, &held) || time.Now().After(deadline) {
			t.Fatalf("lock did not release when k6 finished: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
