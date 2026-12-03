package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "runrecord:", err)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	if len(args) > 0 {
		switch {
		case args[0] == "exec" && len(args) >= 2:
			path, err := exec.LookPath(args[1])
			if err != nil {
				return 1, err
			}
			if err := syscall.Setpgid(0, 0); err != nil {
				return 1, fmt.Errorf("set process group: %w", err)
			}
			return 1, syscall.Exec(path, args[1:], os.Environ())
		case args[0] == "identity" && len(args) == 2:
			commit, err := runrecord.GitCommit(args[1])
			if err != nil {
				return 1, err
			}
			hash, err := runrecord.ConfigHash(args[1])
			if err != nil {
				return 1, err
			}
			fmt.Println(commit, hash)
			return 0, nil
		case args[0] == "check" && len(args) == 3:
			if err := runrecord.Check(args[1], args[2]); err != nil {
				if errors.Is(err, runrecord.ErrDuplicate) {
					return 2, err
				}
				return 1, err
			}
			return 0, nil
		case args[0] == "workers-init" && len(args) == 2:
			if err := runrecord.InitWorkers(args[1]); err != nil {
				return 1, err
			}
			return 0, nil
		case args[0] == "sample" && (len(args) == 5 || len(args) == 6 || len(args) == 8):
			if err := sampleCPU(args[1], args[2], args[3], args[4], args[5:]...); err != nil {
				return 1, err
			}
			return 0, nil
		case args[0] == "write" && len(args) == 6:
			valid, err := runrecord.Write(args[1], args[2], args[3], args[4] == "yes", args[5] == "yes")
			if err != nil {
				return 1, err
			}
			fmt.Println(valid)
			return 0, nil
		}
	}
	return 2, errors.New("expected exec CMD [ARGS...], identity ROOT, check CSV ID, workers-init FILE, sample LOG CPU_LOG CONTAINER DURATION [WORKERS_FILE], or write DIR CSV SIGNAL CAPTURE_FAILED SAMPLING_FAILED")
}
