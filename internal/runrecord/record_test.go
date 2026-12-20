package runrecord

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func testEnvironment() environment {
	env := environment{
		Name: "run", Scenario: "pilot-A", StartedAt: "2026-11-29T10:00:00Z",
		GitCommit: strings.Repeat("a", 40), ConfigHash: strings.Repeat("b", 64),
		Containers: []container{
			{Name: "cloudadapt-k6-run", Status: "exited", CPUSet: "0,1"},
			{Name: "worker3", Status: "running", CPUSet: "5"},
			{Name: "worker2", Status: "running", CPUSet: "4"},
			{Name: "worker1", Status: "running", CPUSet: "3", NanoCPUs: 1500000000, CPUQuota: 200000, CPUPeriod: 100000},
			{Name: "proxy", Status: "running", CPUSet: "2"},
		},
	}
	env.Load.Policy, env.Load.Seed, env.Load.Rate = "rr", json.RawMessage("0"), "200"
	return env
}

func TestConfigHashRealConfigFiles(t *testing.T) {
	root := copyConfigFiles(t)
	hash, err := ConfigHash(root)
	if err != nil {
		t.Fatal(err)
	}
	const want = "a4e356ffcbba43dc4f2916f3b921494ea149d84b7a1cb5a70883a9630b4ea3f7"
	if hash != want {
		t.Fatalf("ConfigHash = %s, want %s", hash, want)
	}
}

func TestConfigHashRepeatedKeys(t *testing.T) {
	for _, tc := range []struct {
		file, field string
	}{
		{"proxy.compose.json", "listen"},
		{"worker.json", "light_bytes"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			root := copyConfigFiles(t)
			path := filepath.Join(root, "config", tc.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			trimmed := strings.TrimSpace(string(data))
			data = []byte(strings.TrimSuffix(trimmed, "}") + `,"` + tc.field + `":0}`)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = ConfigHash(root)
			want := `repeated JSON key "` + tc.field + `"`
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("ConfigHash error = %v, want %q", err, want)
			}
		})
	}
}

func TestConfigHashRepeatedKeysRoutesException(t *testing.T) {
	t.Run("proxy allows case-distinct route paths", func(t *testing.T) {
		root := copyConfigFiles(t)
		path := filepath.Join(root, "config", "proxy.compose.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = []byte(strings.Replace(string(data), `"routes": {"/light": "light", "/cpu": "cpu", "/io": "io"}`, `"routes": {"/light": "light", "/Light": "cpu"}`, 1))
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ConfigHash(root); err != nil {
			t.Fatalf("ConfigHash error = %v, want case-distinct proxy routes accepted", err)
		}
	})

	t.Run("worker rejects case-distinct route paths", func(t *testing.T) {
		root := copyConfigFiles(t)
		path := filepath.Join(root, "config", "worker.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = []byte(strings.TrimSuffix(strings.TrimSpace(string(data)), "}") + `,"routes":{"/a":1,"/A":2}}`)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = ConfigHash(root)
		const want = `repeated JSON key "/A"`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("ConfigHash error = %v, want %q", err, want)
		}
	})
}

func copyConfigFiles(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"proxy.compose.json", "worker.json"} {
		data, err := os.ReadFile(filepath.Join("../../config", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "config", name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func testSummary(attempts, successes, dropped string) metrics {
	return metrics{
		"http_reqs{scenario:measure}":          {"count": json.RawMessage(attempts)},
		"measured_successful_requests":         {"count": json.RawMessage(successes)},
		"dropped_iterations{scenario:measure}": {"count": json.RawMessage(dropped)},
		"measured_success_duration":            {"p(50)": json.RawMessage("0"), "p(95)": json.RawMessage("1.23456789"), "p(99)": json.RawMessage("3")},
	}
}

func TestRunRecordFields(t *testing.T) {
	env := testEnvironment()
	row, result := evaluate(env, testSummary("100", "99", "0"), nil, []float64{0, 160}, "", true, nil)
	const expectedHeader = "run_id,utc_start,location,scenario,seed,policy,ingress,cpu_limits,offered_rps,attempts,successes,dropped,p50_ms,p95_ms,p99_ms,cpu_sd,fallback_rate,credits_min,detection_s,repair_s,cost_usd,run_valid,invalid_reason,git_commit,config_hash"
	want := append(strings.Split("run|2026-11-29T10:00:00Z|local|pilot-A|0|rr|not_applicable|proxy=cpuset:2;worker1=cpuset:3,cpus:1.5,quota:200000/100000;worker2=cpuset:4;worker3=cpuset:5;k6=cpuset:0,1|200|100|99|0|0|1.23456789|3|unavailable|not_applicable|not_applicable|not_applicable|not_applicable|not_applicable|true|not_applicable", "|"), env.GitCommit, env.ConfigHash)
	if !slices.Equal(row, want) || !result.Valid || result.Mean != 80.0 || result.Peak != 160.0 || result.Dropped != 0.0 {
		t.Fatalf("row = %q, want %q; checks = %+v", row, want, result)
	}
	path := filepath.Join(t.TempDir(), "runs.csv")
	if err := Append(path, row); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(path, "run"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("preflight duplicate: %v", err)
	}
	if err := Append(path, row); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("append duplicate: %v", err)
	}
	second := slices.Clone(row)
	second[0], second[5] = "another", ""
	if err := Append(path, second); err == nil {
		t.Fatal("empty field accepted")
	}
	second[5] = "rr"
	if err := Append(path, second); err != nil {
		t.Fatal(err)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(strings.NewReader(string(final))).ReadAll()
	if err != nil || !reflect.DeepEqual(records, [][]string{strings.Split(expectedHeader, ","), row, second}) ||
		!strings.HasPrefix(string(final), string(first)) {
		t.Fatalf("unexpected CSV: %v\n%s", err, final)
	}
	wrong := filepath.Join(t.TempDir(), "runs.csv")
	writeFixture(t, wrong, "wrong,header\n")
	if err := Append(wrong, row); err == nil {
		t.Fatal("wrong header accepted")
	}

	env.Load.Policy = "halb"
	env.Load.Target = "http://worker1:8080"
	row, result = evaluate(env, testSummary("0", "0", "0"), nil, []float64{0}, "", true, nil)
	if !slices.Equal(row[9:15], []string{"0", "0", "0", unavailable, unavailable, unavailable}) ||
		row[16] != notApplicable || result.Dropped != unavailable || !result.Valid {
		t.Fatalf("zero-count record = %q, checks = %+v", row, result)
	}
}

func TestRunValidity(t *testing.T) {
	tests := []struct {
		name, signal string
		change       func(*environment, metrics)
		samples      []float64
		badSummary   bool
		reasons      []string
	}{
		{name: "exact boundaries with list", samples: []float64{160}},
		{name: "exact boundaries with range", samples: []float64{160}, change: func(e *environment, m metrics) { e.Containers[0].CPUSet = "0-1" }},
		{name: "one CPU spike", samples: []float64{0, 160.01}, reasons: []string{"generator CPU peak 160.01% exceeds 160%"}},
		{name: "no sample", reasons: []string{"no samples"}},
		{name: "dropped above boundary", samples: []float64{1}, change: func(e *environment, m metrics) {
			m["http_reqs{scenario:measure}"]["count"] = json.RawMessage("98")
		}, reasons: []string{"1 dropped, 98 attempts"}},
		{name: "failed exit", samples: []float64{1}, change: func(e *environment, m metrics) { e.K6ExitCode = 99 }, reasons: []string{"k6 exit code 99"}},
		{name: "stopped worker", samples: []float64{1}, change: func(e *environment, m metrics) { e.Containers[1].Status = "exited" }, reasons: []string{"lab check failed: worker3 is exited"}},
		{name: "missing worker", samples: []float64{1}, change: func(e *environment, m metrics) { e.Containers = e.Containers[:4] }, reasons: []string{"no inspectable container"}},
		{name: "empty cpuset", samples: []float64{1}, change: func(e *environment, m metrics) { e.Containers[0].CPUSet = "" }, reasons: []string{"invalid cpuset"}},
		{name: "missing summary", samples: []float64{1}, badSummary: true, reasons: []string{"summary missing or unreadable"}},
		{name: "missing metric", samples: []float64{1}, change: func(e *environment, m metrics) { delete(m, "measured_success_duration") }, reasons: []string{"summary missing metrics"}},
		{name: "dirty inputs", samples: []float64{1}, change: func(e *environment, m metrics) { e.GitCommit += "-dirty" }, reasons: []string{"uncommitted changes"}},
		{name: "signal", samples: []float64{1}, signal: "SIGINT", reasons: []string{"interrupted by SIGINT"}},
		{name: "combined", signal: "SIGTERM", badSummary: true, change: func(e *environment, m metrics) {
			e.K6ExitCode = 99
			e.Containers[1].Status = "exited"
			e.GitCommit += "-dirty"
		}, reasons: []string{"no samples", "exit code 99", "lab check failed", "summary missing or unreadable", "uncommitted changes", "interrupted by SIGTERM"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, summary := testEnvironment(), testSummary("99", "97", "1")
			if tc.change != nil {
				tc.change(&env, summary)
			}
			var summaryErr error
			if tc.badSummary {
				summaryErr = os.ErrNotExist
			}
			row, result := evaluate(env, summary, summaryErr, tc.samples, tc.signal, true, nil)
			if result.Valid != (len(tc.reasons) == 0) || len(result.Reasons) != len(tc.reasons) {
				t.Fatalf("checks = %+v, want reasons %q", result, tc.reasons)
			}
			for i, reason := range tc.reasons {
				if !strings.Contains(result.Reasons[i], reason) {
					t.Errorf("reason %d = %q, want %q", i, result.Reasons[i], reason)
				}
			}
			if len(tc.reasons) > 0 && (row[21] != "false" || row[22] != strings.Join(result.Reasons, "; ")) {
				t.Errorf("invalid CSV fields = %q", row[21:23])
			}
			if tc.badSummary && !slices.Equal(row[9:15], []string{unavailable, unavailable, unavailable, unavailable, unavailable, unavailable}) {
				t.Errorf("missing summary fields = %q", row[9:15])
			}
		})
	}
}

func TestFallbackFlag(t *testing.T) {
	base := testEnvironment()
	base.Load.Policy, base.Load.Target = "halb", "http://proxy:8080"
	tests := []struct {
		name                string
		capture             fallbackCapture
		wantRate            string
		wantFlag, wantValid bool
		wantReason          string
	}{
		{name: "above five percent", capture: fallbackCapture{Start: fallbackSnapshot{Decisions: 10, Fallbacks: 1}, End: fallbackSnapshot{Decisions: 49, Fallbacks: 3}}, wantRate: "0.05128205128205128", wantFlag: true, wantValid: true},
		{name: "exactly five percent", capture: fallbackCapture{End: fallbackSnapshot{Decisions: 20, Fallbacks: 1}}, wantRate: "0.05", wantValid: true},
		{name: "below five percent", capture: fallbackCapture{End: fallbackSnapshot{Decisions: 21, Fallbacks: 1}}, wantRate: "0.047619047619047616", wantValid: true},
		{name: "zero fallbacks", capture: fallbackCapture{End: fallbackSnapshot{Decisions: 10}}, wantRate: "0", wantValid: true},
		{name: "zero decisions", capture: fallbackCapture{}, wantRate: unavailable, wantReason: "zero routing decisions"},
		{name: "decision counter down", capture: fallbackCapture{Start: fallbackSnapshot{Decisions: 2}, End: fallbackSnapshot{Decisions: 1}}, wantRate: unavailable, wantReason: "routing decisions counter went down"},
		{name: "fallback counter down", capture: fallbackCapture{Start: fallbackSnapshot{Decisions: 2, Fallbacks: 1}, End: fallbackSnapshot{Decisions: 3}}, wantRate: unavailable, wantReason: "fallback counter went down"},
		{name: "failed read", capture: fallbackCapture{Error: "start: connection refused"}, wantRate: unavailable, wantReason: "missing fallback telemetry"},
		{name: "warmup excluded by start baseline", capture: fallbackCapture{Start: fallbackSnapshot{Decisions: 1000, Fallbacks: 500}, End: fallbackSnapshot{Decisions: 1010, Fallbacks: 501}}, wantRate: "0.1", wantFlag: true, wantValid: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row, result := evaluate(base, testSummary("10", "10", "0"), nil, []float64{0}, "", true, nil, tc.capture)
			if row[16] != tc.wantRate || result.FallbackFlag != tc.wantFlag || result.Valid != tc.wantValid {
				t.Fatalf("fallback=%q, flag=%t, valid=%t checks=%+v", row[16], result.FallbackFlag, result.Valid, result)
			}
			if tc.wantReason != "" && !strings.Contains(strings.Join(result.Reasons, "; "), tc.wantReason) {
				t.Fatalf("reasons = %q, want %q", result.Reasons, tc.wantReason)
			}
		})
	}
	t.Run("non HALB policy", func(t *testing.T) {
		env := base
		env.Load.Policy = "rr"
		row, result := evaluate(env, testSummary("10", "10", "0"), nil, []float64{0}, "", true, nil)
		if row[16] != notApplicable || result.FallbackFlag || !result.Valid {
			t.Fatalf("row=%q checks=%+v", row, result)
		}
	})
	t.Run("worker target", func(t *testing.T) {
		env := base
		env.Load.Target = "http://worker1:8080"
		row, result := evaluate(env, testSummary("10", "10", "0"), nil, []float64{0}, "", true, nil)
		if row[16] != notApplicable || result.FallbackFlag || !result.Valid {
			t.Fatalf("row=%q checks=%+v", row, result)
		}
	})
}

func TestConfigHash(t *testing.T) {
	root := t.TempDir()
	proxy := filepath.Join(root, "config", "proxy.compose.json")
	worker := filepath.Join(root, "config", "worker.json")
	writeFixture(t, worker, `{"a":{"y":0,"x":2}}`)
	writeFixture(t, proxy, `{"a":1e2,"b":["test",4]}`)
	original, err := ConfigHash(root)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(original) {
		t.Fatalf("hash = %q, err = %v", original, err)
	}
	for _, tc := range []struct {
		name, proxyJSON, workerJSON string
		same                        bool
	}{
		{"worker key order and whitespace", `{"a":1e2,"b":["test",4]}`, `{ "a": { "x":2, "y":0 } }`, true},
		{"proxy key order and whitespace", `{"b": ["test", 4], "a": 1e2}`, `{"a":{"y":0,"x":2}}`, true},
		{"proxy number text", `{"a":100,"b":["test",4]}`, `{"a":{"y":0,"x":2}}`, false},
		{"proxy value", `{"a":1e2,"b":["test",5]}`, `{"a":{"y":0,"x":2}}`, false},
		{"proxy added field", `{"a":1e2,"b":["test",4],"c":{}}`, `{"a":{"y":0,"x":2}}`, false},
		{"proxy removed field", `{"a":1e2}`, `{"a":{"y":0,"x":2}}`, false},
		{"worker value only", `{"a":1e2,"b":["test",4]}`, `{"a":{"y":0,"x":3}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFixture(t, proxy, tc.proxyJSON)
			writeFixture(t, worker, tc.workerJSON)
			hash, err := ConfigHash(root)
			if err != nil || (hash == original) != tc.same {
				t.Errorf("hash = %q, same = %v, err = %v", hash, tc.same, err)
			}
		})
	}
	writeFixture(t, proxy, `{} {}`)
	if _, err := ConfigHash(root); err == nil {
		t.Fatal("trailing config data accepted")
	}
}

func TestGitCommit(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "--quiet")
	config := filepath.Join(root, "config", "worker.json")
	writeFixture(t, config, "{}")
	git("add", "--", "config/worker.json")
	git("-c", "user.name=Pilot Test", "-c", "user.email=pilot@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "initial")
	want := git("rev-parse", "HEAD")
	check := func(t *testing.T, suffix string) {
		t.Helper()
		got, err := GitCommit(root)
		if err != nil || got != want+suffix {
			t.Fatalf("commit = %q, want %q: %v", got, want+suffix, err)
		}
	}
	check(t, "")
	for _, tc := range []struct {
		path, suffix string
	}{
		{"notes.md", ""},
		{"cmd/proxy/main.go", "-dirty"},
		{"internal/router/proxy.go", "-dirty"},
		{"config/worker.json", "-dirty"},
		{"deploy/compose.yaml", "-dirty"},
		{"experiments/new.js", "-dirty"},
		{"rust/src/lib.rs", "-dirty"},
		{"rust/target/debug/bin", ""},
		{"go.mod", "-dirty"},
		{"go.sum", "-dirty"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path := filepath.Join(root, tc.path)
			writeFixture(t, path, "{ }")
			check(t, tc.suffix)
			if path == config {
				writeFixture(t, config, "{}")
			} else if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func writeFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWriteKilledWorkerAndDetectionS(t *testing.T) {
	dir := t.TempDir()
	env := testEnvironment()
	env.Name = "e07-run"
	env.Scenario = "E07"
	env.EndedAt = ""
	env.Load.Faults = "worker1:kill:20"
	env.Containers[0].Name = "cloudadapt-k6-e07-run"
	for i := range env.Containers {
		if env.Containers[i].Name == "worker1" {
			env.Containers[i].Status = "exited"
		}
	}
	envBytes, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "env.json"), envBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "k6.log"), []byte("measure_start\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services.log"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	summaryBytes, err := json.Marshal(map[string]any{"metrics": testSummary("100", "100", "0")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), summaryBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "k6_cpu.log"), []byte("10%\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"),
		[]byte(`{"event":"detection_summary","time":"2026-11-29T10:00:20Z","backend":"worker1","detection_s":2.25,"passive_ejection_s":0.05,"effective_exclusion_s":0.05}`+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	csvPath := filepath.Join(dir, "runs.csv")
	valid, err := Write(dir, csvPath, "", false, false)
	if err != nil || !valid {
		t.Fatalf("Write valid=%t err=%v", valid, err)
	}
	f, err := os.Open(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1][18] != "2.25" {
		t.Fatalf("CSV detection_s = %v, want 2.25", rows)
	}
}

func TestRebuild(t *testing.T) {
	writeJSONFile := func(t *testing.T, path string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, path, string(data))
	}
	readRows := func(t *testing.T, csvPath string) [][]string {
		t.Helper()
		f, err := os.Open(csvPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		rows, err := csv.NewReader(f).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}

	t.Run("valid halb with detection_s and no writes to run dir", func(t *testing.T) {
		dir := t.TempDir()
		env := testEnvironment()
		env.Name = "rebuild-valid"
		env.Scenario = "E07"
		env.Load.Policy = "halb"
		env.Load.Target = "http://proxy:8080"
		env.Load.Faults = "worker1:kill:20"
		env.Containers[0].Name = "cloudadapt-k6-rebuild-valid"
		for i := range env.Containers {
			if env.Containers[i].Name == "worker1" {
				env.Containers[i].Status = "exited"
			}
		}
		writeJSONFile(t, filepath.Join(dir, "env.json"), env)
		writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
			"fallback_rate":   0.025,
			"run_valid":       true,
			"invalid_reasons": []string{},
		})
		writeJSONFile(t, filepath.Join(dir, "summary.json"), map[string]any{
			"metrics": testSummary("100", "99", "0"),
		})
		writeFixture(t, filepath.Join(dir, "k6.log"), "measure_start\n")
		writeFixture(t, filepath.Join(dir, "events.jsonl"),
			`{"event":"detection_summary","time":"2026-11-29T10:00:20Z","backend":"worker1","detection_s":3.25}`+"\n")

		beforeEntries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		csvPath := filepath.Join(t.TempDir(), "runs.csv")
		valid, err := Rebuild(dir, csvPath)
		if err != nil || !valid {
			t.Fatalf("Rebuild valid=%t err=%v", valid, err)
		}
		afterEntries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(beforeEntries) != len(afterEntries) {
			t.Fatalf("run dir modified: before=%d after=%d", len(beforeEntries), len(afterEntries))
		}

		rows := readRows(t, csvPath)
		if len(rows) != 2 {
			t.Fatalf("rows len = %d, want 2", len(rows))
		}
		want := append(
			strings.Split("rebuild-valid|2026-11-29T10:00:00Z|local|E07|0|halb|not_applicable|proxy=cpuset:2;worker1=cpuset:3,cpus:1.5,quota:200000/100000;worker2=cpuset:4;worker3=cpuset:5;k6=cpuset:0,1|200|100|99|0|0|1.23456789|3|unavailable|0.025|not_applicable|3.25|not_applicable|not_applicable|true|not_applicable", "|"),
			env.GitCommit, env.ConfigHash,
		)
		if !slices.Equal(rows[1], want) {
			t.Fatalf("row = %q\nwant %q", rows[1], want)
		}
		if _, err := Rebuild(dir, csvPath); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("duplicate Rebuild err = %v, want ErrDuplicate", err)
		}
	})

	t.Run("uses recorded validity without rejudging", func(t *testing.T) {
		dir := t.TempDir()
		env := testEnvironment()
		env.Name = "rebuild-invalid"
		env.Containers[0].Name = "cloudadapt-k6-rebuild-invalid"
		writeJSONFile(t, filepath.Join(dir, "env.json"), env)
		writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
			"fallback_rate":   "unavailable",
			"run_valid":       false,
			"invalid_reasons": []string{"sleep during run", "CPU sampling failed"},
		})
		writeJSONFile(t, filepath.Join(dir, "summary.json"), map[string]any{
			"metrics": testSummary("50", "50", "0"),
		})
		writeFixture(t, filepath.Join(dir, "k6.log"), "measure_start\n")

		csvPath := filepath.Join(t.TempDir(), "runs.csv")
		valid, err := Rebuild(dir, csvPath)
		if err != nil || valid {
			t.Fatalf("Rebuild valid=%t err=%v, want false, nil", valid, err)
		}
		row := readRows(t, csvPath)[1]
		if row[16] != "unavailable" || row[21] != "false" || row[22] != "sleep during run; CPU sampling failed" {
			t.Fatalf("recorded fields = %q", []string{row[16], row[21], row[22]})
		}
	})

	t.Run("missing summary produces unavailable metrics", func(t *testing.T) {
		dir := t.TempDir()
		env := testEnvironment()
		env.Name = "rebuild-no-summary"
		env.Containers[0].Name = "cloudadapt-k6-rebuild-no-summary"
		writeJSONFile(t, filepath.Join(dir, "env.json"), env)
		writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
			"fallback_rate":   "not_applicable",
			"run_valid":       false,
			"invalid_reasons": []string{"k6 summary missing or unreadable"},
		})
		writeFixture(t, filepath.Join(dir, "k6.log"), "measure_start\n")

		csvPath := filepath.Join(t.TempDir(), "runs.csv")
		valid, err := Rebuild(dir, csvPath)
		if err != nil || valid {
			t.Fatalf("Rebuild valid=%t err=%v", valid, err)
		}
		row := readRows(t, csvPath)[1]
		wantCols := []string{unavailable, unavailable, unavailable, unavailable, unavailable, unavailable}
		if !slices.Equal(row[9:15], wantCols) {
			t.Fatalf("summary cols = %q, want %q", row[9:15], wantCols)
		}
	})

	t.Run("errors on missing or invalid env and checks", func(t *testing.T) {
		csvPath := filepath.Join(t.TempDir(), "runs.csv")
		missingEnv := t.TempDir()
		if _, err := Rebuild(missingEnv, csvPath); err == nil {
			t.Fatal("expected error for missing env.json")
		}

		missingChecks := t.TempDir()
		writeJSONFile(t, filepath.Join(missingChecks, "env.json"), testEnvironment())
		if _, err := Rebuild(missingChecks, csvPath); err == nil {
			t.Fatal("expected error for missing checks.json")
		}

		badChecks := t.TempDir()
		writeJSONFile(t, filepath.Join(badChecks, "env.json"), testEnvironment())
		writeJSONFile(t, filepath.Join(badChecks, "checks.json"), map[string]any{
			"fallback_rate": "not_applicable",
		})
		if _, err := Rebuild(badChecks, csvPath); err == nil {
			t.Fatal("expected error for missing run_valid in checks.json")
		}

		emptyReasons := t.TempDir()
		writeJSONFile(t, filepath.Join(emptyReasons, "env.json"), testEnvironment())
		writeJSONFile(t, filepath.Join(emptyReasons, "checks.json"), map[string]any{
			"fallback_rate":   "not_applicable",
			"run_valid":       false,
			"invalid_reasons": []string{},
		})
		if _, err := Rebuild(emptyReasons, csvPath); err == nil {
			t.Fatal("expected error for invalid run without invalid_reasons")
		}
	})

	seedCSV := func(t *testing.T) (string, string) {
		t.Helper()
		csvPath := filepath.Join(t.TempDir(), "runs.csv")
		row, _ := evaluate(testEnvironment(), testSummary("10", "10", "0"), nil, []float64{0}, "", true, nil)
		if err := Append(csvPath, row); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(csvPath)
		if err != nil {
			t.Fatal(err)
		}
		return csvPath, string(data)
	}

	assertCSVUnchanged := func(t *testing.T, csvPath, want string) {
		t.Helper()
		got, err := os.ReadFile(csvPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("csv changed on error:\ngot:  %s\nwant: %s", got, want)
		}
	}

	t.Run("rejects hollow valid folder without modifying csv", func(t *testing.T) {
		dir := t.TempDir()
		env := testEnvironment()
		env.Name = "rebuild-hollow"
		writeJSONFile(t, filepath.Join(dir, "env.json"), env)
		writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
			"fallback_rate":   "not_applicable",
			"run_valid":       true,
			"invalid_reasons": []string{},
		})
		csvPath, before := seedCSV(t)
		if _, err := Rebuild(dir, csvPath); err == nil {
			t.Fatal("expected error for hollow valid folder")
		}
		assertCSVUnchanged(t, csvPath, before)
	})

	t.Run("rejects valid run with unreadable summary or absent measured phase", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			summaryBody string
			k6Log       *string
		}{
			{
				name:        "corrupt summary.json",
				summaryBody: "{",
				k6Log:       new("measure_start\n"),
			},
			{
				name:        "missing k6.log",
				summaryBody: `{"metrics":{"http_reqs{scenario:measure}":{"count":10},"measured_successful_requests":{"count":10},"dropped_iterations{scenario:measure}":{"count":0},"measured_success_duration":{"p(50)":1,"p(95)":2,"p(99)":3}}}`,
			},
			{
				name:        "k6.log without measure_start",
				summaryBody: `{"metrics":{"http_reqs{scenario:measure}":{"count":10},"measured_successful_requests":{"count":10},"dropped_iterations{scenario:measure}":{"count":0},"measured_success_duration":{"p(50)":1,"p(95)":2,"p(99)":3}}}`,
				k6Log:       new("warmup only\n"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				env := testEnvironment()
				env.Name = "rebuild-bad-" + strings.ReplaceAll(tc.name, " ", "-")
				writeJSONFile(t, filepath.Join(dir, "env.json"), env)
				writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
					"fallback_rate":   "not_applicable",
					"run_valid":       true,
					"invalid_reasons": []string{},
				})
				writeFixture(t, filepath.Join(dir, "summary.json"), tc.summaryBody)
				if tc.k6Log != nil {
					writeFixture(t, filepath.Join(dir, "k6.log"), *tc.k6Log)
				}
				csvPath, before := seedCSV(t)
				if _, err := Rebuild(dir, csvPath); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				assertCSVUnchanged(t, csvPath, before)
			})
		}
	})

	t.Run("rejects valid run with unavailable counts or percentiles", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			metrics metrics
		}{
			{
				name:    "missing counts",
				metrics: metrics{},
			},
			{
				name: "missing duration percentiles",
				metrics: metrics{
					"http_reqs{scenario:measure}":          {"count": json.RawMessage("10")},
					"measured_successful_requests":         {"count": json.RawMessage("10")},
					"dropped_iterations{scenario:measure}": {"count": json.RawMessage("0")},
				},
			},
			{
				name:    "zero successes yields unavailable percentiles",
				metrics: testSummary("10", "0", "0"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				env := testEnvironment()
				env.Name = "rebuild-unavail-" + strings.ReplaceAll(tc.name, " ", "-")
				writeJSONFile(t, filepath.Join(dir, "env.json"), env)
				writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
					"fallback_rate":   "not_applicable",
					"run_valid":       true,
					"invalid_reasons": []string{},
				})
				writeJSONFile(t, filepath.Join(dir, "summary.json"), map[string]any{"metrics": tc.metrics})
				writeFixture(t, filepath.Join(dir, "k6.log"), "measure_start\n")
				csvPath, before := seedCSV(t)
				if _, err := Rebuild(dir, csvPath); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				assertCSVUnchanged(t, csvPath, before)
			})
		}
	})

	t.Run("rejects invalid run needing summary or measured phase", func(t *testing.T) {
		t.Run("missing summary without summary reason", func(t *testing.T) {
			dir := t.TempDir()
			writeJSONFile(t, filepath.Join(dir, "env.json"), testEnvironment())
			writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
				"fallback_rate":   "not_applicable",
				"run_valid":       false,
				"invalid_reasons": []string{"CPU sampling failed"},
			})
			writeFixture(t, filepath.Join(dir, "k6.log"), "measure_start\n")
			csvPath, before := seedCSV(t)
			if _, err := Rebuild(dir, csvPath); err == nil {
				t.Fatal("expected error when summary.json missing without recorded reason")
			}
			assertCSVUnchanged(t, csvPath, before)
		})

		t.Run("missing measure_start without measured phase reason", func(t *testing.T) {
			dir := t.TempDir()
			writeJSONFile(t, filepath.Join(dir, "env.json"), testEnvironment())
			writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
				"fallback_rate":   "not_applicable",
				"run_valid":       false,
				"invalid_reasons": []string{"CPU sampling failed"},
			})
			writeJSONFile(t, filepath.Join(dir, "summary.json"), map[string]any{
				"metrics": testSummary("10", "10", "0"),
			})
			writeFixture(t, filepath.Join(dir, "k6.log"), "warmup\n")
			csvPath, before := seedCSV(t)
			if _, err := Rebuild(dir, csvPath); err == nil {
				t.Fatal("expected error when measure_start missing without recorded reason")
			}
			assertCSVUnchanged(t, csvPath, before)
		})
	})

	t.Run("allows recorded invalid runs with unavailable values", func(t *testing.T) {
		t.Run("measured phase never started", func(t *testing.T) {
			dir := t.TempDir()
			env := testEnvironment()
			env.Name = "rebuild-no-measure"
			writeJSONFile(t, filepath.Join(dir, "env.json"), env)
			writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
				"fallback_rate":   "not_applicable",
				"run_valid":       false,
				"invalid_reasons": []string{"measured phase never started"},
			})
			writeJSONFile(t, filepath.Join(dir, "summary.json"), map[string]any{
				"metrics": testSummary("10", "10", "0"),
			})
			writeFixture(t, filepath.Join(dir, "k6.log"), "warmup\n")
			csvPath := filepath.Join(t.TempDir(), "runs.csv")
			valid, err := Rebuild(dir, csvPath)
			if err != nil || valid {
				t.Fatalf("Rebuild valid=%t err=%v, want false, nil", valid, err)
			}
			row := readRows(t, csvPath)[1]
			wantCols := []string{unavailable, unavailable, unavailable, unavailable, unavailable, unavailable}
			if !slices.Equal(row[9:15], wantCols) {
				t.Fatalf("cols = %q, want %q", row[9:15], wantCols)
			}
		})

		t.Run("missing metric in summary", func(t *testing.T) {
			dir := t.TempDir()
			env := testEnvironment()
			env.Name = "rebuild-missing-p95"
			writeJSONFile(t, filepath.Join(dir, "env.json"), env)
			writeJSONFile(t, filepath.Join(dir, "checks.json"), map[string]any{
				"fallback_rate":   "not_applicable",
				"run_valid":       false,
				"invalid_reasons": []string{"k6 summary missing metrics: measured_success_duration.p(95)"},
			})
			m := testSummary("10", "10", "0")
			delete(m["measured_success_duration"], "p(95)")
			writeJSONFile(t, filepath.Join(dir, "summary.json"), map[string]any{"metrics": m})
			writeFixture(t, filepath.Join(dir, "k6.log"), "measure_start\n")
			csvPath := filepath.Join(t.TempDir(), "runs.csv")
			valid, err := Rebuild(dir, csvPath)
			if err != nil || valid {
				t.Fatalf("Rebuild valid=%t err=%v, want false, nil", valid, err)
			}
			row := readRows(t, csvPath)[1]
			if row[12] != "0" || row[13] != unavailable || row[14] != "3" {
				t.Fatalf("percentiles = %q, want [0 unavailable 3]", row[12:15])
			}
		})
	})
}
