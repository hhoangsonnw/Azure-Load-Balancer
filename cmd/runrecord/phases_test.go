package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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
				err := runPhases(ctx, plan, path, &tape, func() error {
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
