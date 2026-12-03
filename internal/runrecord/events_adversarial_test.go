package runrecord

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPB49AdversarialFaultEvidenceValidation(t *testing.T) {
	const readiness = `proxy-1 | 2026-12-03T00:00:00Z {"event":"readiness_changed","time":"2026-12-03T00:00:00Z"}` + "\n"
	const activated = `worker1-1 | 2026-12-03T00:00:02Z {"event":"workload_fault_activate","time":"2026-12-03T00:00:02Z","changed":true}` + "\n"
	const cleared = `worker1-1 | 2026-12-03T00:00:03Z {"event":"workload_fault_deactivate","time":"2026-12-03T00:00:03Z","changed":true,"received":10,"failed":5}` + "\n"
	for _, tc := range []struct {
		name, workerLog string
		requestRecorded bool
		onSent, offSent time.Duration
	}{
		{"numeric activation before measurement", activated + cleared, true, -time.Second, 2 * time.Second},
		{"numeric window observed after measurement", activated + cleared, true, 5 * time.Second, 6 * time.Second},
		{"extra activation after clear", activated + cleared + strings.ReplaceAll(activated, "00:00:02Z", "00:00:04Z"), true, time.Second, 2 * time.Second},
		{"run ended before scheduled window", "", false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string, data []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("services.log", []byte(readiness+tc.workerLog))
			start := time.Date(2026, 12, 3, 0, 0, 1, 0, time.UTC)
			plan := FaultPlan{
				Duration: 4 * time.Second,
				Windows:  []FaultWindow{{Service: "worker1", On: time.Second, Off: 2 * time.Second}},
				Backends: map[string]string{"worker1": "worker1"},
			}
			journal := []PhaseEvent{{Event: "run_start", Time: start}}
			end := start.Add(plan.Duration)
			if tc.requestRecorded {
				journal = append(journal,
					PhaseEvent{Event: "fault_injected", Time: start.Add(time.Second), SentTime: start.Add(tc.onSent), Service: "worker1", Signal: "ALRM"},
					PhaseEvent{Event: "fault_cleared", Time: start.Add(2 * time.Second), SentTime: start.Add(tc.offSent), Service: "worker1", Signal: "VTALRM"})
			} else {
				end = start.Add(time.Millisecond)
			}
			journal = append(journal, PhaseEvent{Event: "run_end", Time: end})
			var data strings.Builder
			encoder := json.NewEncoder(&data)
			for _, event := range journal {
				if err := encoder.Encode(event); err != nil {
					t.Fatal(err)
				}
			}
			write("phases.jsonl", []byte(data.String()))
			if reasons := BuildEvents(dir, filepath.Join(dir, "phases.jsonl"), plan); len(reasons) == 0 {
				got, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				t.Fatalf("missing invalidation, archived events:\n%s", got)
			}
		})
	}
}

func TestPB49AdversarialEventWallClock(t *testing.T) {
	dir := t.TempDir()
	// A backward wall-clock adjustment between ejection and the first
	// post-cooldown selection does not move the proxy's monotonic clock.
	const services = `proxy-1 | 2026-12-03T00:00:01Z {"event":"readiness_changed","time":"2026-12-03T00:00:01Z","backend":"worker1","since_start_ms":0,"seq":1}
proxy-1 | 2026-12-03T00:00:02.2Z {"event":"ejected","time":"2026-12-03T00:00:02.2Z","backend":"worker1","since_start_ms":1200,"generation":1,"seq":2}
proxy-1 | 2026-12-03T00:00:01.91Z {"event":"probe_start","time":"2026-12-03T00:00:01.9Z","backend":"worker1","since_start_ms":1210,"generation":1,"seq":4}
proxy-1 | 2026-12-03T00:00:01.92Z {"event":"half_open","time":"2026-12-03T00:00:01.9Z","backend":"worker1","since_start_ms":1210,"generation":1,"seq":3}
`
	const phases = `{"event":"run_start","time":"2026-12-03T00:00:01.1Z"}
{"event":"run_end","time":"2026-12-03T00:00:03Z"}
`
	for name, content := range map[string]string{"services.log": services, "phases.jsonl": phases} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if reasons := BuildEvents(dir, filepath.Join(dir, "phases.jsonl"), FaultPlan{}); len(reasons) != 0 {
		t.Fatalf("unexpected event errors: %v", reasons)
	}
	var sequence []string
	err := scanLines(filepath.Join(dir, "events.jsonl"), func(line []byte) error {
		var event struct{ Event string }
		if err := json.Unmarshal(line, &event); err != nil {
			return err
		}
		sequence = append(sequence, event.Event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"readiness_changed", "run_start", "ejected", "half_open", "probe_start", "run_end"}
	if !slices.Equal(sequence, want) {
		t.Fatalf("archived sequence after wall clock moved back = %v, want %v", sequence, want)
	}
}
