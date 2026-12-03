package runrecord

import (
	"encoding/json"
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
	const off = "2026-12-03T00:00:02Z"
	const end = "2026-12-03T00:00:03Z"
	proxy := `proxy-1 | 2026-12-03T00:00:01Z {"event":"readiness_changed","time":"2026-12-03T00:00:00.5Z","backend":"custom","ready":true}
proxy-1 | 2026-12-03T00:00:01Z {"msg":"assigned","time":"2026-12-03T00:00:01Z"}
proxy-1 | 2026-12-03T00:00:01Z {"event":"ejected","time":"2026-12-03T00:00:01.5Z","backend":"custom","failures":3}
`
	workerOn := `worker1-1 | 2026-12-03T00:00:01Z {"event":"workload_fault_activate","time":"2026-12-03T00:00:01.000002Z","changed":true}
worker1-1 | 2026-12-03T00:00:02Z {"event":"workload_fault_burst_used_up","time":"2026-12-03T00:00:01.9Z"}
`
	workerOff := `worker1-1 | 2026-12-03T00:00:02Z {"event":"workload_fault_deactivate","time":"2026-12-03T00:00:02.004Z","changed":true,"received":3,"failed":2}
`
	for _, tc := range []struct {
		name, services, commandError, wantReason string
		blockOutput                              bool
	}{
		{"complete", proxy + workerOn + workerOff, "", "", false},
		{"missing readiness", workerOn + workerOff, "", "no readiness_changed", false},
		{"old worker", proxy, "", "no matching workload_fault_activate", false},
		{"missing clear", proxy + workerOn, "", "no matching workload_fault_deactivate", false},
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
				{Event: "fault_injected", Time: at(on), Service: "worker1", Signal: "ALRM", Error: tc.commandError},
				{Event: "fault_cleared", Time: at(off), Service: "worker1", Signal: "VTALRM"},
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
				Duration: 3 * time.Second,
				Windows:  []FaultWindow{{Service: "worker1", On: time.Second, Off: 2 * time.Second}},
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
						"requested_time": off, "time": "2026-12-03T00:00:02.004Z", "backend": "custom",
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
