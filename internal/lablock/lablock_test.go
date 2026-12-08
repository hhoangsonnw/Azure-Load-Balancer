package lablock_test

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

var holder = lablock.Info{
	Kind: "test campaign", PID: 123, Checkout: "/test/checkout",
	Started: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
}

func lockPath(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	path, err := lablock.Path()
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(os.Getenv("HOME"), ".cloudadapt", "lab.lock") {
		t.Fatalf("unexpected lock path: %s", path)
	}
	folder, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if folder.Mode().Perm() != 0o700 {
		t.Fatalf("lock directory mode = %v", folder.Mode())
	}
	return path
}

func acquire(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := lablock.Acquire(path, holder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func TestLabLockExclusive(t *testing.T) {
	path := lockPath(t)
	acquire(t, path)
	result := make(chan error, 1)
	go func() {
		file, err := lablock.Acquire(path, lablock.Info{Kind: "other"})
		if file != nil {
			_ = file.Close()
		}
		result <- err
	}()
	var err error
	select {
	case err = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("second acquire blocked")
	}
	var held *lablock.HeldError
	if !errors.As(err, &held) || held.Holder != holder {
		t.Fatalf("second acquire = %v, want holder %+v", err, holder)
	}
	for _, detail := range []string{holder.Kind, "123", holder.Checkout, "2026-12-08"} {
		if !strings.Contains(err.Error(), detail) {
			t.Errorf("conflict %q lacks %q", err, detail)
		}
	}
}

func processArgs(mode, path string, args ...string) []string {
	return append([]string{os.Args[0], "-test.run=^TestLabLockProcess$", "--", mode, path}, args...)
}

func process(t *testing.T, mode, path string, args ...string) *exec.Cmd {
	t.Helper()
	argv := processArgs(mode, path, args...)
	return exec.CommandContext(t.Context(), argv[0], argv[1:]...)
}

func TestLabLockProcess(t *testing.T) {
	if len(os.Args) < 5 || os.Args[2] != "--" {
		return
	}
	mode, path := os.Args[3], os.Args[4]
	switch mode {
	case "acquire":
		acquire(t, path)
		fmt.Println("held")
		_, _ = os.Stdin.Read(make([]byte, 1))
	case "exec", "nested-exec":
		info := holder
		if mode == "nested-exec" {
			info.Kind = "nested pilot"
		}
		if err := lablock.Exec(path, info, os.Args[5:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "check":
		fd := lablock.FD
		if len(os.Args) > 5 {
			if _, err := fmt.Sscan(os.Args[5], &fd); err != nil {
				t.Fatal(err)
			}
		}
		var actual, expected syscall.Stat_t
		if err := syscall.Stat(path, &expected); err != nil {
			t.Fatal(err)
		}
		if syscall.Fstat(fd, &actual) == nil && actual.Dev == expected.Dev && actual.Ino == expected.Ino {
			t.Fatal("child inherited the lock from Acquire")
		}
	}
}

func TestLabLockFreedWhenHolderKilled(t *testing.T) {
	path := lockPath(t)
	cmd := process(t, "acquire", path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	if ready, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || ready != "held\n" {
		t.Fatalf("child did not acquire lock: %q, %v", ready, err)
	}
	_, err = lablock.Acquire(path, holder)
	var held *lablock.HeldError
	if !errors.As(err, &held) {
		t.Fatalf("child lock = %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("child exited successfully after SIGKILL")
	}
	acquire(t, path)
}

func TestLabLockNested(t *testing.T) {
	path := lockPath(t)
	inner := processArgs("nested-exec", path, "/bin/sh", "-c", `grep -q 'test campaign' "$1" && echo nested`, "nested", path)
	output, err := process(t, "exec", path, inner...).CombinedOutput()
	if err != nil || string(output) != "nested\n" {
		t.Fatalf("nested exec = %q, %v", output, err)
	}
}

func TestLabLockForeignDescriptor(t *testing.T) {
	path := lockPath(t)
	acquire(t, path)
	for _, tc := range []struct{ name, path string }{
		{"different file", filepath.Join(t.TempDir(), "foreign")},
		{"independent open of same file", path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := os.OpenFile(tc.path, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			cmd := process(t, "exec", path, "/bin/echo", "ran the command")
			cmd.ExtraFiles = make([]*os.File, lablock.FD-2)
			cmd.ExtraFiles[lablock.FD-3] = file
			output, err := cmd.CombinedOutput()
			if err == nil || strings.Contains(string(output), "ran the command") || !strings.Contains(string(output), holder.Kind) {
				t.Fatalf("foreign descriptor exec = %q, %v", output, err)
			}
		})
	}
}

func TestLabLockNotInherited(t *testing.T) {
	path := lockPath(t)
	file := acquire(t, path)
	cmd := process(t, "check", path, fmt.Sprint(file.Fd()))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child descriptor check: %v\n%s", err, output)
	}
}

func TestLabExecKeepsExitStatusAndSignals(t *testing.T) {
	path := lockPath(t)
	for _, tc := range []struct {
		name, command string
		code          int
		signal        syscall.Signal
	}{
		{"exit", "exit 37", 37, -1},
		{"signal", "kill -TERM $$", -1, syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := process(t, "exec", path, "/bin/sh", "-c", tc.command).Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.code || exit.Sys().(syscall.WaitStatus).Signal() != tc.signal {
				t.Fatalf("exec status = %v, want code %d and signal %v", err, tc.code, tc.signal)
			}
		})
	}
}
