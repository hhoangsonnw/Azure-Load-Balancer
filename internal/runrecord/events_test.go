package runrecord

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFaultPlan(t *testing.T) {
	for _, tc := range []struct {
		name, faults string
		valid        bool
	}{
		{"none", "", true},
		{"start and end", "worker2:start:end", true},
		{"adjacent and independent", "worker1:12:15,worker1:0:12,worker3:2.5:12.000001", true},
		{"same worker overlap", "worker1:0:5,worker1:4:6", false},
		{"duplicate", "worker1:0:5,worker1:0:5", false},
		{"equal times", "worker1:1:1.0", false},
		{"reversed", "worker1:1:0", false},
		{"outside duration", "worker1:1:60", false},
		{"extra worker", "worker4:1:5", false},
		{"trailing comma", "worker1:0:5,", false},
		{"negative", "worker1:-1:5", false},
		{"exponent", "worker1:1e1:11", false},
		{"end at start", "worker1:end:5", false},
		{"start at end", "worker1:1:start", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PrepareFaults("../../", "config/proxy.passive-sample.json", "60s", tc.faults)
			if (err == nil) != tc.valid {
				t.Fatalf("got plan %+v, error %v, valid=%t", plan, err, tc.valid)
			}
			if tc.name == "start and end" {
				want := []FaultWindow{{Service: "worker2", BeforeLoad: true, Off: time.Minute}}
				if !slices.Equal(plan.Windows, want) || plan.Backends["worker2"] != "worker2" {
					t.Errorf("plan = %+v, want window %+v", plan, want)
				}
			}
		})
	}
}

func TestPilotConfigPaths(t *testing.T) {
	root := copyConfigFiles(t)
	const proxy = "config/proxy.compose.json"
	const worker = "config/worker.json"
	old, err := ConfigHash(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ConfigHash(root, proxy, worker); err != nil || got != old {
		t.Fatalf("explicit defaults = %s, %v, want %s", got, err, old)
	}
	for _, path := range []string{"/tmp/worker.json", "worker.json", "config/../worker.json", "config/missing", "config", "config/link"} {
		t.Run(path, func(t *testing.T) {
			if path == "config/link" {
				outside := filepath.Join(t.TempDir(), "worker.json")
				if err := os.WriteFile(outside, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(root, path)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ConfigHash(root, proxy, path); err == nil {
				t.Fatalf("accepted config %q", path)
			}
		})
	}
	path := filepath.Join(root, "config", "other.json")
	if err := os.WriteFile(path, []byte(`{"light_bytes":123}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := ConfigHash(root, proxy, "config/other.json"); err != nil || got == old {
		t.Fatalf("custom config = %s, %v, expected different hash", got, err)
	}
}

func TestBuildEvents(t *testing.T) {
	const start = "2026-12-03T00:00:00Z"
	const on = "2026-12-03T00:00:01Z"
	const off = "2026-12-03T00:00:30Z"
	const end = "2026-12-03T00:00:31Z"
	proxy := `proxy-1 | 2026-12-03T00:00:01Z {"event":"readiness_changed","time":"2026-12-03T00:00:00.5Z","backend":"custom","ready":true}
proxy-1 | 2026-12-03T00:00:01Z {"msg":"assigned","time":"2026-12-03T00:00:01Z"}
proxy-1 | 2026-12-03T00:00:01Z {"event":"ejected","time":"2026-12-03T00:00:01.5Z","backend":"custom","failures":3}
`
	workerOn := `worker1-1 | 2026-12-03T00:00:01Z {"event":"workload_fault_activate","time":"2026-12-03T00:00:01.000002Z","changed":true}
worker1-1 | 2026-12-03T00:00:02Z {"event":"workload_fault_burst_used_up","time":"2026-12-03T00:00:01.9Z"}
`
	workerOff := `worker1-1 | 2026-12-03T00:00:30Z {"event":"workload_fault_deactivate","time":"2026-12-03T00:00:30.004Z","changed":true,"received":3,"failed":2}
`
	strayClear := `worker1-1 | 2026-12-03T00:00:02Z {"event":"workload_fault_deactivate","time":"2026-12-03T00:00:02Z","changed":true,"received":3,"failed":2}
worker1-1 | 2026-12-03T00:00:30Z {"event":"workload_fault_deactivate","time":"2026-12-03T00:00:30Z","changed":false,"received":0,"failed":0}
`
	for _, tc := range []struct {
		name, services, commandError, wantReason string
		blockOutput                              bool
	}{
		{"complete", proxy + workerOn + workerOff, "", "", false},
		{"missing readiness", workerOn + workerOff, "", "no readiness_changed", false},
		{"old worker", proxy, "", "no matching workload_fault_activate", false},
		{"missing clear", proxy + workerOn, "", "no matching workload_fault_deactivate", false},
		{"stray early clear", proxy + workerOn + strayClear, "", "unrequested workload_fault_deactivate for worker1", false},
		{"signal failed", proxy + workerOn + workerOff, "exit status 1", "signal ALRM", false},
		{"write failed", proxy + workerOn + workerOff, "", "write events.jsonl", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "services.log"), []byte(tc.services), 0600); err != nil {
				t.Fatal(err)
			}
			at := func(s string) time.Time {
				value, err := time.Parse(time.RFC3339Nano, s)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			journal := filepath.Join(dir, "journal")
			records := []PhaseEvent{
				{Event: "run_start", Time: at(start)},
				{Event: "fault_injected", Time: at(on), SentTime: at(on), Service: "worker1", Signal: "ALRM", Error: tc.commandError},
				{Event: "fault_cleared", Time: at(off), SentTime: at(off), Service: "worker1", Signal: "VTALRM"},
				{Event: "run_end", Time: at(end)},
			}
			file, err := os.Create(journal)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range records {
				if err := json.NewEncoder(file).Encode(event); err != nil {
					t.Fatal(err)
				}
			}
			file.Close()
			path := filepath.Join(dir, "events.jsonl")
			if tc.blockOutput {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			plan := FaultPlan{
				Duration: 31 * time.Second,
				Windows:  []FaultWindow{{Service: "worker1", On: time.Second, Off: 30 * time.Second}},
				Backends: map[string]string{"worker1": "custom"},
			}
			reasons := BuildEvents(dir, journal, plan)
			if got := strings.Join(reasons, "; "); (tc.wantReason == "" && got != "") || !strings.Contains(got, tc.wantReason) {
				t.Fatalf("reasons = %q, want %q", got, tc.wantReason)
			}
			if tc.name != "complete" {
				return
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				var event map[string]any
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatal(err)
				}
				name := event["event"].(string)
				names = append(names, name)
				if name == "fault_cleared" {
					for key, want := range map[string]any{
						"requested_time": off, "time": "2026-12-03T00:00:30.004Z", "backend": "custom",
						"difference_ms": float64(4), "received": float64(3), "failed": float64(2),
					} {
						if !reflect.DeepEqual(event[key], want) {
							t.Errorf("%s = %v, want %v", key, event[key], want)
						}
					}
				}
			}
			want := []string{"run_start", "readiness_changed", "fault_injected", "ejected", "fault_burst_used_up", "fault_cleared", "run_end"}
			if !slices.Equal(names, want) {
				t.Fatalf("events = %v, want %v", names, want)
			}
		})
	}
}

func TestBuildEventsWithWorkerClockOffset(t *testing.T) {
	start := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	const duration = 4 * time.Second
	plan := FaultPlan{
		Duration: duration,
		Windows: []FaultWindow{
			{Service: "worker1", On: time.Second, Off: 3 * time.Second},
			{Service: "worker2", BeforeLoad: true, Off: 2 * time.Second},
			{Service: "worker3", On: 2500 * time.Millisecond, Off: duration},
			{Service: "worker1", On: 3 * time.Second, Off: duration},
		},
		Backends: map[string]string{"worker1": "one", "worker2": "two", "worker3": "three"},
	}
	records := []PhaseEvent{
		{Event: "fault_injected", Service: "worker2", Signal: "ALRM", Time: start.Add(-50 * time.Millisecond)},
		{Event: "run_start", Time: start},
		{Event: "fault_injected", Service: "worker1", Signal: "ALRM", Time: start.Add(time.Second)},
		{Event: "fault_cleared", Service: "worker2", Signal: "VTALRM", Time: start.Add(2 * time.Second)},
		{Event: "fault_injected", Service: "worker3", Signal: "ALRM", Time: start.Add(2500 * time.Millisecond)},
		{Event: "fault_cleared", Service: "worker1", Signal: "VTALRM", Time: start.Add(3 * time.Second)},
		{Event: "fault_injected", Service: "worker1", Signal: "ALRM", Time: start.Add(3 * time.Second)},
		{Event: "run_end", Time: start.Add(duration)},
		{Event: "fault_cleared", Service: "worker3", Signal: "VTALRM", Time: start.Add(duration)},
		{Event: "fault_cleared", Service: "worker1", Signal: "VTALRM", Time: start.Add(duration)},
	}
	for _, shift := range []time.Duration{-2 * time.Second, -200 * time.Millisecond, 200 * time.Millisecond, 2 * time.Second} {
		t.Run(shift.String(), func(t *testing.T) {
			var logs, journal strings.Builder
			logs.WriteString(`proxy-1 | timestamp {"event":"readiness_changed","time":"2026-12-03T00:00:00Z"}` + "\n")
			encoder := json.NewEncoder(&journal)
			for _, event := range records {
				if event.Service != "" {
					event.SentTime = event.Time.Add(10 * time.Millisecond)
					observed := "workload_fault_activate"
					if event.Signal == "VTALRM" {
						observed = "workload_fault_deactivate"
					}
					fmt.Fprintf(&logs, "%s-1 | timestamp {\"event\":%q,\"time\":%q,\"changed\":true,\"received\":1,\"failed\":1}\n",
						event.Service, observed, event.Time.Add(5*time.Millisecond+shift).Format(time.RFC3339Nano))
				}
				if err := encoder.Encode(event); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			for name, content := range map[string]string{"services.log": logs.String(), "phases.jsonl": journal.String()} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if reasons := BuildEvents(dir, filepath.Join(dir, "phases.jsonl"), plan); len(reasons) != 0 {
				t.Fatalf("worker clock shift %s invalidated the run: %v", shift, reasons)
			}
		})
	}
}

func TestCheckFaultWindowsRejectsInvalidSignalTiming(t *testing.T) {
	start := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	const duration = 4 * time.Second
	for _, tc := range []struct {
		name                 string
		beforeLoad           bool
		off, onSent, offSent time.Duration
	}{
		{"start activation at run_start", true, 2 * time.Second, 0, 2 * time.Second},
		{"numeric clear before schedule", false, 2 * time.Second, time.Second, 1500 * time.Millisecond},
		{"numeric clear after run_end", false, 2 * time.Second, time.Second, 5 * time.Second},
		{"end clear at run_end", false, duration, time.Second, duration},
		{"clear returned before activation", false, 2 * time.Second, 3 * time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := FaultWindow{Service: "worker1", On: time.Second, Off: tc.off}
			on := start.Add(window.On)
			if tc.beforeLoad {
				window.BeforeLoad, window.On = true, 0
				on = start.Add(-time.Second)
			}
			off := start.Add(window.Off)
			plan := FaultPlan{Duration: duration, Windows: []FaultWindow{window}}
			faults := map[string][]faultObservation{"worker1": {
				{PhaseEvent{Event: "fault_injected", Time: on, SentTime: start.Add(tc.onSent)}, on},
				{PhaseEvent{Event: "fault_cleared", Time: off, SentTime: start.Add(tc.offSent)}, off},
			}}
			if reasons := checkFaultWindows(plan, start, start.Add(duration), faults); len(reasons) == 0 {
				t.Fatal("invalid host signal timing accepted")
			}
		})
	}
}
