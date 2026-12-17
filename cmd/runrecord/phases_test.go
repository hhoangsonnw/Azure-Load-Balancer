package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func TestFaultPhases(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		name := "normal"
		if interrupted {
			name = "interrupted"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "k6.log")
			if err := os.WriteFile(path, []byte("measure_start\n"), 0600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				plan := runrecord.FaultPlan{
					Duration: 10 * time.Second,
					Windows: []runrecord.FaultWindow{
						{Service: "worker1", BeforeLoad: true, Off: 10 * time.Second},
						{Service: "worker2", On: time.Second, Off: 2 * time.Second},
						{Service: "worker3", On: 5 * time.Second, Off: 7 * time.Second},
					},
				}
				var tape bytes.Buffer
				var signals []string
				var signalReturns []time.Time
				var once bool
				err := runPhases(ctx, plan, path, &tape, func() bool { return false }, func() error {
					if !slices.Equal(signals, []string{"worker1:ALRM"}) {
						t.Fatalf("signals before k6 = %v", signals)
					}
					if interrupted {
						go func() {
							time.Sleep(3 * time.Second)
							cancel()
						}()
					}
					return nil
				}, func(service, signal string) error {
					signals = append(signals, service+":"+signal)
					time.Sleep(time.Millisecond)
					signalReturns = append(signalReturns, time.Now())
					if service == "worker1" && signal == "VTALRM" && !once {
						once = true
						return errors.New("temporary signal failure")
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"worker1:ALRM", "worker2:ALRM", "worker2:VTALRM"}
				if !interrupted {
					want = append(want, "worker3:ALRM", "worker3:VTALRM")
				}
				want = append(want, "worker1:VTALRM", "worker1:VTALRM")
				if !slices.Equal(signals, want) {
					t.Errorf("signals = %v, want %v", signals, want)
				}
				var start, end time.Time
				dec := json.NewDecoder(&tape)
				for {
					var event runrecord.PhaseEvent
					if err := dec.Decode(&event); errors.Is(err, io.EOF) {
						break
					} else if err != nil {
						t.Fatal(err)
					}
					if event.Service != "" {
						if len(signalReturns) == 0 || !event.SentTime.Equal(signalReturns[0]) {
							t.Fatalf("journal sent_time for %s %s = %s, remaining signal returns %v",
								event.Service, event.Signal, event.SentTime, signalReturns)
						}
						signalReturns = signalReturns[1:]
					}
					switch {
					case event.Event == "run_start":
						start = event.Time
					case event.Event == "run_end":
						end = event.Time
					case event.Service == "worker1" && event.Signal == "VTALRM":
						if end.IsZero() || !event.Time.Equal(end) {
							t.Errorf("end signal scheduled at %s, run_end %s", event.Time, end)
						}
					case event.Service == "worker2" && event.Signal == "ALRM":
						if !event.Time.Equal(start.Add(time.Second)) {
							t.Errorf("numeric signal at %s, run_start %s", event.Time, start)
						}
					}
				}
				if len(signalReturns) != 0 {
					t.Errorf("journal is missing signal returns %v", signalReturns)
				}
				wantDuration := plan.Duration
				if interrupted {
					wantDuration = 3 * time.Second
				}
				if end.Sub(start) != wantDuration {
					t.Errorf("measured window = %v, want %v", end.Sub(start), wantDuration)
				}
			})
		})
	}
}

func TestFaultPhasesOrphanBeforeStart(t *testing.T) {
	if dir := os.Getenv("CLOUDADAPT_TEST_ORPHAN_PHASES"); dir != "" {
		if err := capturePhases(filepath.Join(dir, "plan"), filepath.Join(dir, "k6.log"),
			filepath.Join(dir, "journal"), filepath.Join(dir, "ready")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "finished"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	plan, err := json.Marshal(runrecord.FaultPlan{
		Duration: time.Second,
		Windows:  []runrecord.FaultWindow{{Service: "worker1", Off: time.Second}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan"), plan, 0o600); err != nil {
		t.Fatal(err)
	}
	pilot := exec.CommandContext(t.Context(), "/bin/bash", "-c", `CLOUDADAPT_PILOT_PID=$$ "$@" & wait`,
		"pilot", os.Args[0], "-test.run=^TestFaultPhasesOrphanBeforeStart$")
	pilot.Env = append(os.Environ(), "CLOUDADAPT_TEST_ORPHAN_PHASES="+dir,
		"DOCKER_HOST=unix://"+filepath.Join(dir, "no-engine"), "DOCKER_CONTEXT=")
	pilot.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := pilot.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-pilot.Process.Pid, syscall.SIGKILL)
		_ = pilot.Wait()
	}()
	await := func(name string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return
			} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
				t.Fatalf("waiting for %s: %v", name, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	await("ready")
	if _, err := os.Stat(filepath.Join(dir, "finished")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fault capture finished before the pilot died: %v", err)
	}
	if err := pilot.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = pilot.Wait()
	await("finished")
	journal, err := os.ReadFile(filepath.Join(dir, "journal"))
	if err != nil || len(journal) != 0 {
		t.Fatalf("orphan activated a fault before measurement: %q, %v", journal, err)
	}
}

func TestFaultPhasesWithKill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k6.log")
	if err := os.WriteFile(path, []byte("measure_start\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		plan := runrecord.FaultPlan{
			Duration: 10 * time.Second,
			Windows:  []runrecord.FaultWindow{{Service: "worker1", Kill: true, On: 3 * time.Second, Off: 10 * time.Second}},
		}
		var tape bytes.Buffer
		var signals []string
		var killed []string
		var originTime time.Time
		err := runPhasesWithKill(ctx, plan, path, &tape, func() bool { return false },
			func() error { return nil },
			func(service, signal string) error {
				signals = append(signals, service+":"+signal)
				return nil
			},
			func(service string) (time.Time, error) {
				killed = append(killed, service)
				time.Sleep(2 * time.Millisecond)
				originTime = time.Now().UTC()
				return originTime, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if len(signals) != 0 {
			t.Fatalf("unexpected VTALRM/ALRM signals on kill: %v", signals)
		}
		if !slices.Equal(killed, []string{"worker1"}) {
			t.Fatalf("killed = %v, want [worker1]", killed)
		}
		var sawKill bool
		dec := json.NewDecoder(&tape)
		for {
			var ev runrecord.PhaseEvent
			if err := dec.Decode(&ev); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if ev.Event == "worker_killed" {
				sawKill = true
				if ev.Signal != "KILL" || !ev.OriginTime.Equal(originTime) {
					t.Fatalf("worker_killed event = %+v, want origin %s", ev, originTime)
				}
			}
		}
		if !sawKill {
			t.Fatal("missing worker_killed event in journal")
		}
	})
}
