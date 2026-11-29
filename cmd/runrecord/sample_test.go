package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSampleCPURejectsSampleWhenPostStatsInspectFails(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("docker", `#!/bin/bash
set -eu
printf '%s\n' "$1" >> "$CALL_LOG"
case $1 in
    inspect)
        [[ ! -e $CALL_LOG.stats ]] || exit 74
        printf 'true\n'
        ;;
    stats)
        : > "$CALL_LOG.stats"
        printf '160.00%%\n'
        ;;
    *) exit 75 ;;
esac
`)
	log := write("k6.log", "measure_start\n")
	cpu := write("k6_cpu.log", "")
	calls := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CALL_LOG", calls)

	err := sampleCPU(log, cpu, "test-k6", "60s")
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 74 || !strings.Contains(err.Error(), "inspect k6 for CPU sampling") {
		t.Errorf("sampling error = %v, want post-stats inspect failure (exit 74)", err)
	}
	if data, err := os.ReadFile(calls); err != nil || string(data) != "inspect\nstats\ninspect\n" {
		t.Errorf("Docker calls = %q (%v), want inspect, stats, inspect", data, err)
	}
	if data, err := os.ReadFile(cpu); err != nil || len(data) != 0 {
		t.Errorf("sample log = %q (%v), want empty", data, err)
	}
}
