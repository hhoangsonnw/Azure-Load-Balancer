package runrecord

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSleepLogInRunWindow(t *testing.T) {
	start := time.Date(2026, 11, 30, 9, 40, 22, 0, time.UTC)
	end := start.Add(3 * time.Second)
	line := "2026-11-30 16:40:23 +0700 Sleep               \tEntering Sleep state due to 'Clamshell Sleep'"
	for _, tc := range []struct {
		name, log, reason string
	}{
		{"inside with offset", line, "system entered sleep at 2026-11-30T09:40:23Z"},
		{"before", strings.Replace(line, "16:40:23", "16:40:21", 1), ""},
		{"after", strings.Replace(line, "16:40:23", "16:40:26", 1), ""},
		{"boundary", strings.Replace(line, "16:40:23", "16:40:22", 1), "system entered sleep"},
		{"malformed timezone", strings.Replace(line, "+0700", "UTC+7", 1), "malformed pmset timestamp"},
		{"unparsed", "PM ASL data store: /var/log/powermanagement\n", "no dated pmset records"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSleepLog(strings.NewReader(tc.log), start, end)
			if tc.reason == "" && err != nil || tc.reason != "" && (err == nil || !strings.Contains(err.Error(), tc.reason)) {
				t.Fatalf("checkSleepLog = %v, want %q", err, tc.reason)
			}
		})
	}
}

func TestCPUSampleGapEdges(t *testing.T) {
	start := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	end := start.Add(30 * time.Second)
	seconds := 10 * time.Second
	for _, tc := range []struct {
		name          string
		first, second time.Duration
		over          bool
	}{
		{"exact at all edges", seconds, 2 * seconds, false},
		{"first gap", seconds + 1, 2 * seconds, true},
		{"interior gap", seconds, 2*seconds + 1, true},
		{"last gap", seconds - 1, 2*seconds - 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSampleGaps(start, end, []time.Time{start.Add(tc.first), start.Add(tc.second)})
			if !tc.over && err != nil || tc.over && (err == nil || !strings.Contains(err.Error(), "10.000000001s exceeds 10s")) {
				t.Fatalf("checkSampleGaps = %v, want over limit = %v", err, tc.over)
			}
		})
	}
}

func TestClassLatencyFromMeasuredSuccesses(t *testing.T) {
	var summary metrics
	err := json.Unmarshal([]byte(`{
		"http_reqs{scenario:measure}":{"count":5},
		"measured_successful_requests":{"count":3},
		"dropped_iterations{scenario:measure}":{"count":0},
		"measured_success_duration":{"p(50)":5,"p(95)":8,"p(99)":9},
		"measured_successful_requests{class:light}":{"count":0},
		"measured_successful_requests{class:cpu}":{"count":3},
		"measured_success_duration{class:cpu}":{"avg":4.5,"p(50)":5,"p(95)":8,"p(99)":9}
	}`), &summary)
	if err != nil {
		t.Fatal(err)
	}
	row, result := evaluate(testEnvironment(), summary, nil, []float64{20}, "", true, nil)
	want := map[string]any{
		"light": unavailable, "io": unavailable,
		"cpu": map[string]json.Number{"count": "3", "mean_ms": "4.5", "p50_ms": "5", "p95_ms": "8", "p99_ms": "9"},
	}
	if len(row) != 25 || !result.Valid || !reflect.DeepEqual(result.ClassLatency, want) {
		t.Fatalf("row = %v, checks = %+v", row, result)
	}
}
