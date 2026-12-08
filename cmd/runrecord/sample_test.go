package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMeasureCPUWaitsForFreshStats(t *testing.T) {
	for _, hang := range []bool{false, true} {
		name := "slow-return"
		if hang {
			name = "hang-until-canceled"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			returned := filepath.Join(dir, "sample-returned")
			started := filepath.Join(dir, "stats-started")
			stub := `#!/bin/bash
set -eu
case $1 in
    inspect)
        if [[ -f $RETURNED ]]; then
            if [[ -f $RETURNED.inspected ]]; then printf 'false\n'; exit; fi
            : > "$RETURNED.inspected"
        fi
        printf 'true\n'
        ;;
    stats)
        : > "$STARTED"
        if [[ $HANG == true ]]; then exec /bin/sleep 60; fi
        /bin/sleep 0.1
        : > "$RETURNED"
        printf '42.50%%\n'
        ;;
    *) exit 75 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("RETURNED", returned)
			t.Setenv("STARTED", started)
			t.Setenv("HANG", strconv.FormatBool(hang))
			cpu, err := os.Create(filepath.Join(dir, "k6_cpu.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer cpu.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- measureCPU(ctx, cpu, "fixture") }()
			if hang {
				for ctx.Err() == nil {
					if _, err := os.Stat(started); err == nil {
						cancel()
						break
					}
					time.Sleep(time.Millisecond)
				}
				if ctx.Err() != context.Canceled {
					t.Fatal("stub did not reach docker stats before deadline")
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("sampler could not finish after docker stats completed or was canceled")
			}
			values, err := os.ReadFile(cpu.Name())
			if err != nil {
				t.Fatal(err)
			}
			stamps, err := os.ReadFile(cpu.Name() + ".times")
			if err != nil {
				t.Fatal(err)
			}
			if hang {
				if len(values) != 0 || len(stamps) != 0 {
					t.Fatalf("canceled stats produced CPU %q and timestamp %q", values, stamps)
				}
				return
			}
			if string(values) != "42.50%\n" {
				t.Fatalf("k6_cpu.log = %q", values)
			}
			stamp, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(stamps)))
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(returned)
			if err != nil {
				t.Fatal(err)
			}
			if stamp.Before(info.ModTime()) {
				t.Fatalf("CPU timestamp %s precedes the stats return marker %s", stamp, info.ModTime())
			}
		})
	}
}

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
