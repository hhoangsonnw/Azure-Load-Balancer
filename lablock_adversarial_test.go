package repo_test

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

func TestLabLockAdversarialEntryPointCredentials(t *testing.T) {
	tool := buildLabTestTool(t, "./cmd/lablock")
	for _, tc := range []struct{ name, command string }{
		{"shell stale PID", `export CLOUDADAPT_LAB_LOCK_PID=0; exec 9</dev/null; exec /bin/bash experiments/climb.sh forged three`},
		{"shell matching PID without descriptor", `export CLOUDADAPT_LAB_LOCK_PID=$$; exec 9>&-; exec /bin/bash experiments/climb.sh forged three`},
		{"shell matching PID with unrelated descriptor", `export CLOUDADAPT_LAB_LOCK_PID=$$; exec 9</dev/null; exec /bin/bash experiments/climb.sh forged three`},
		{"python matching PID with unrelated descriptor", `export CLOUDADAPT_LAB_LOCK_PID=$$; exec 9</dev/null; exec python3 experiments/analysis/guard-fixture.py`},
		{"python matching PID with independently opened lock", `export CLOUDADAPT_LAB_LOCK_PID=$$; exec 9<"$HOME/.cloudadapt/lab.lock"; exec python3 experiments/analysis/guard-fixture.py`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLabFixture(t, tool)
			writeLabFixture(t, filepath.Join(f.home, ".cloudadapt/bin/lablock"), mustRead(t, tool))
			writeLabFixture(t, filepath.Join(f.root, "experiments/analysis/guard-fixture.py"), []byte(`import lablock
lablock.hold("python fixture")
print("past the guard")
`))
			f.hold(t)
			out, err := f.command(t, "/bin/bash", "-c", tc.command).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "other checkout campaign") {
				t.Errorf("entry point failed to refuse the second actor: %v\n%s", err, out)
			}
			for _, path := range []string{f.calls, filepath.Join(f.root, "results")} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("entry point touched %s while another actor held the lock: %v", filepath.Base(path), err)
				}
			}
		})
	}
}

func awaitLabAdversarialFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatalf("waiting for %s: %v", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLabLockAdversarialMakeLeavesLockWithActiveCommand(t *testing.T) {
	f := newLabFixture(t, buildLabTestTool(t, "./cmd/lablock"))
	ready, release := filepath.Join(f.home, "ready"), filepath.Join(f.home, "release")
	f.env = append(f.env, "READY="+ready, "RELEASE="+release)
	writeLabFixture(t, filepath.Join(filepath.Dir(f.root), "bin/docker"), []byte(`#!/bin/bash
set -eu
[[ "$*" == 'compose -f deploy/compose.yaml --profile monitoring down --remove-orphans' ]]
touch "$READY"
until [[ -f $RELEASE ]]; do /bin/sleep 0.02; done
`))
	makeCmd := f.command(t, "make", "lab-down")
	makeCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := makeCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-makeCmd.Process.Pid, syscall.SIGKILL)
		_ = makeCmd.Wait()
	}()
	awaitLabAdversarialFile(t, ready)
	if err := makeCmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = makeCmd.Wait()
	path := filepath.Join(f.home, ".cloudadapt", "lab.lock")
	second, err := lablock.Acquire(path, lablock.Info{Kind: "second actor"})
	if second != nil {
		second.Close()
	}
	var held *lablock.HeldError
	if !errors.As(err, &held) || held.Holder.Kind != "make lab-down" {
		t.Fatalf("lock after make exits, before fake Compose exits = %v", err)
	}
	writeLabFixture(t, release, nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		second, err := lablock.Acquire(path, lablock.Info{Kind: "second actor"})
		if err == nil {
			second.Close()
			break
		}
		if !errors.As(err, &held) || time.Now().After(deadline) {
			t.Fatalf("lock after fake Compose exits = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLabLockAdversarialKilledPilotStillHasFaultChild(t *testing.T) {
	f := newLabFixture(t, buildLabTestTool(t, "./cmd/lablock"))
	bin := filepath.Join(filepath.Dir(f.root), "bin")
	for name, body := range map[string]string{
		"curl": "printf 200",
		"caffeinate": `if [[ -e /dev/fd/9 ]]; then touch "$HOME/awake-had-lock"; fi
touch "$HOME/awake-checked"`,
		"git": "case $1 in rev-parse) printf '%040d\\n' 1;; status) :;; *) exit 1;; esac",
		"docker": `case "$1:$3" in
    kill:ALRM)
        printf '%s\n' "$PPID" > "$HOME/phase-pid.tmp"
        mv "$HOME/phase-pid.tmp" "$HOME/phase-pid"
        until [[ -f $HOME/continue ]]; do /bin/sleep 0.01; done
        touch "$HOME/fault-sent" ;;
    kill:VTALRM)
        touch "$HOME/cleanup-started"
        until [[ -f $HOME/cleanup-continue ]]; do /bin/sleep 0.01; done ;;
    ps:*|compose:*) : ;;
    *) exit 1 ;;
esac`,
	} {
		writeLabFixture(t, filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"))
	}
	writeLabFixture(t, filepath.Join(f.root, "config/proxy.compose.json"), []byte(`{"backends":[{"name":"worker1","url":"http://worker1:8080"}]}`))
	writeLabFixture(t, filepath.Join(f.root, "config/worker.json"), []byte(`{"workload_fault":{"profile":"error"}}`))
	// Darwin's Unix socket path limit is shorter than testing.T.TempDir paths.
	socketDir, err := os.MkdirTemp("/tmp", "pb57-engine-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "socket")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	engine := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"Id":"fake-worker","Labels":{"com.docker.compose.service":"worker1"}}]`)
	})}
	go engine.Serve(listener)
	defer engine.Close()
	f.env = append(f.env, "DOCKER_CONTEXT=", "DOCKER_HOST=unix://"+socket,
		"FAULTS=worker1:start:end", "RECORD_TOOL="+buildLabTestTool(t, "./cmd/runrecord"))
	pilot := f.command(t, "/bin/bash", "experiments/pilot.sh", "fault-race")
	pilot.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := os.MkdirAll(f.home, 0o700); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(f.home, "pilot-log"))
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
		if t.Failed() {
			t.Logf("pilot output: %s", mustRead(t, log.Name()))
		}
	}()
	marker := filepath.Join(f.home, "phase-pid")
	awaitLabAdversarialFile(t, marker)
	awaitLabAdversarialFile(t, filepath.Join(f.home, "awake-checked"))
	if _, err := os.Stat(filepath.Join(f.home, "awake-had-lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("keep-awake inherited the lock: %v", err)
	}
	var phasePID int
	if _, err := fmt.Sscan(string(mustRead(t, marker)), &phasePID); err != nil || phasePID <= 1 {
		t.Fatalf("invalid fault child PID %d: %v", phasePID, err)
	}
	defer func() { _ = syscall.Kill(-phasePID, syscall.SIGKILL) }()
	if err := pilot.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = pilot.Wait()
	path := filepath.Join(f.home, ".cloudadapt", "lab.lock")
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		second, err := lablock.Acquire(path, lablock.Info{Kind: "second actor"})
		if err == nil {
			defer second.Close()
			writeLabFixture(t, filepath.Join(f.home, "continue"), nil)
			awaitLabAdversarialFile(t, filepath.Join(f.home, "fault-sent"))
			t.Fatal("the fault child sent its mutation after the second actor acquired the lab")
		}
		var held *lablock.HeldError
		if !errors.As(err, &held) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	writeLabFixture(t, filepath.Join(f.home, "continue"), nil)
	awaitLabAdversarialFile(t, filepath.Join(f.home, "fault-sent"))
	awaitLabAdversarialFile(t, filepath.Join(f.home, "cleanup-started"))
	if lock, err := lablock.Acquire(path, lablock.Info{Kind: "second actor"}); err == nil {
		lock.Close()
		t.Fatal("second actor acquired the lab during fault cleanup")
	} else if held := (*lablock.HeldError)(nil); !errors.As(err, &held) {
		t.Fatal(err)
	}
	writeLabFixture(t, filepath.Join(f.home, "cleanup-continue"), nil)
	deadline = time.Now().Add(5 * time.Second)
	for {
		second, err := lablock.Acquire(path, lablock.Info{Kind: "second actor"})
		if err == nil {
			second.Close()
			return
		}
		var held *lablock.HeldError
		if !errors.As(err, &held) || time.Now().After(deadline) {
			t.Fatalf("lab lock was not released after orphaned fault cleanup: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
