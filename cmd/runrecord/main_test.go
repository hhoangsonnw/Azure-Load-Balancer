package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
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
