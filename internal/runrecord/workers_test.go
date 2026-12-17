package runrecord

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type captureTransport func(*http.Request) (*http.Response, error)

func (transport captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func captureResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body))}
}

func TestFallbackMetricsSumHALBDecisions(t *testing.T) {
	body := "proxy_routing_decisions_total{backend=\"a\",class=\"light\",policy=\"halb\"} 10\n" +
		"proxy_routing_decisions_total{backend=\"b\",class=\"io\",policy=\"halb\"} 4\n" +
		"proxy_routing_decisions_total{backend=\"c\",class=\"light\",policy=\"halbx\"} 100\n" +
		"proxy_routing_decisions_total{backend=\"d\",class=\"light\",policy=\"rr\"} 200\n" +
		"proxy_halb_fallback_total 3\n"
	client := &http.Client{Transport: captureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "http://127.0.0.1:18080/metrics" {
			t.Errorf("metrics URL = %s", req.URL)
		}
		return captureResponse(http.StatusOK, body), nil
	}), Timeout: workerRequestTimeout}
	sources := WorkerSources{metrics: client}
	snapshot, err := sources.fallbackMetrics(context.Background())
	if err != nil || snapshot != (fallbackSnapshot{Decisions: 14, Fallbacks: 3}) {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}

	client.Transport = captureTransport(func(*http.Request) (*http.Response, error) {
		return captureResponse(http.StatusOK, "proxy_halb_fallback_total 0\n"), nil
	})
	if _, err := sources.fallbackMetrics(context.Background()); err == nil || !strings.Contains(err.Error(), "missing proxy_routing_decisions_total") {
		t.Fatalf("missing decision counter error = %v", err)
	}
}

func TestFallbackMetricsParsePrometheusExponentCounters(t *testing.T) {
	body := "proxy_routing_decisions_total{backend=\"a\",class=\"light\",policy=\"halb\"} 1e+06\n" +
		"proxy_routing_decisions_total{backend=\"b\",class=\"io\",policy=\"halb\"} 1.234567e+06\n" +
		"proxy_halb_fallback_total 1e+06\n"
	client := &http.Client{Transport: captureTransport(func(*http.Request) (*http.Response, error) {
		return captureResponse(http.StatusOK, body), nil
	}), Timeout: workerRequestTimeout}
	snapshot, err := (WorkerSources{metrics: client}).fallbackMetrics(context.Background())
	if err != nil || snapshot != (fallbackSnapshot{Decisions: 2_234_567, Fallbacks: 1_000_000}) {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
}

func TestParseMetricCounterRejectsInvalidValues(t *testing.T) {
	for _, raw := range []string{"-1", "1.5", "NaN", "+Inf", "1.8446744073709552e+19"} {
		t.Run(raw, func(t *testing.T) {
			if _, err := parseMetricCounter(raw); err == nil {
				t.Fatalf("parseMetricCounter(%q) accepted invalid counter", raw)
			}
		})
	}
}

func TestWorkersJSONMeasuredPhaseDelta(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workers.json")
	synctest.Test(t, func(t *testing.T) {
		measuring, finish := context.WithCancel(context.Background())
		defer finish()
		engine := captureTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.RawQuery != "stream=false&one-shot=true" {
				t.Errorf("unexpected stats query %q", req.URL.RawQuery)
			}
			switch req.URL.Path {
			case "/containers/first/stats":
				if measuring.Err() == nil {
					return captureResponse(200, `{"read":"2026-12-07T01:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":3000000000},"throttling_data":{"periods":100,"throttled_periods":8,"throttled_time":73000000000000000}}}`), nil
				}
				return captureResponse(200, `{"read":"2026-12-07T01:00:02Z","cpu_stats":{"cpu_usage":{"total_usage":4500000000},"throttling_data":{"periods":110,"throttled_periods":8,"throttled_time":73000000000000001}}}`), nil
			case "/containers/second/stats":
				if measuring.Err() == nil {
					return captureResponse(200, `{"cpu_stats":{"throttling_data":{"periods":2,"throttled_periods":0,"throttled_time":0}}}`), nil
				}
				return captureResponse(200, `{"cpu_stats":{"throttling_data":{"periods":1,"throttled_periods":0}}}`), nil
			case "/containers/third/stats":
				if measuring.Err() == nil {
					return captureResponse(200, `{"cpu_stats":{"throttling_data":{"periods":0,"throttled_periods":0,"throttled_time":0}}}`), nil
				}
				return captureResponse(200, `{"read":"0001-01-01T00:00:00Z","cpu_stats":{"throttling_data":{"periods":0,"throttled_periods":0,"throttled_time":0}}}`), nil
			default:
				t.Errorf("unexpected stats path %q", req.URL.Path)
				return captureResponse(404, ""), nil
			}
		})
		metrics := captureTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/metrics" {
				t.Errorf("unexpected metrics path %q", req.URL.Path)
			}
			switch req.URL.Host {
			case "127.0.0.1:18081":
				return captureResponse(200, "# TYPE go_sched_gomaxprocs_threads gauge\ngo_sched_gomaxprocs_threads 2\n"), nil
			case "127.0.0.1:18082":
				return captureResponse(200, "go_sched_gomaxprocs_threads 1\n"), nil
			case "127.0.0.1:18083":
				return captureResponse(200, "go_threads 4\n"), nil
			default:
				t.Errorf("unexpected metrics host %q", req.URL.Host)
				return captureResponse(404, ""), nil
			}
		})
		sources := WorkerSources{
			engine:  &http.Client{Transport: engine, Timeout: workerRequestTimeout},
			metrics: &http.Client{Transport: metrics, Timeout: workerRequestTimeout},
			ids:     map[string]string{"worker1": "first", "worker2": "second", "worker3": "third"},
		}
		done := make(chan error, 1)
		go func() { done <- sources.Capture(measuring, path) }()
		synctest.Wait()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("capture completed before phase ended: %v", err)
		}
		finish()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var results map[string]workerResult
	if err := json.Unmarshal(data, &results); err != nil {
		t.Fatal(err)
	}
	want := map[string]workerResult{
		"worker1": {float64(2), float64(10), float64(0), float64(1), 0.75},
		"worker2": {float64(1), unavailable, float64(0), unavailable, nil},
		"worker3": {unavailable, unavailable, unavailable, unavailable, nil},
	}
	if len(results) != len(want) {
		t.Fatalf("workers.json = %s", data)
	}
	for name, expected := range want {
		if results[name] != expected {
			t.Errorf("%s: got %+v, want %+v", name, results[name], expected)
		}
	}
}

func TestCaptureFallbackSnapshotsMeasuredPhase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workers.json")
	synctest.Test(t, func(t *testing.T) {
		measuring, finish := context.WithCancel(context.Background())
		defer finish()
		metrics := captureTransport(func(*http.Request) (*http.Response, error) {
			if measuring.Err() == nil {
				return captureResponse(200, "proxy_routing_decisions_total{policy=\"halb\"} 1000\nproxy_halb_fallback_total 500\n"), nil
			}
			return captureResponse(200, "proxy_routing_decisions_total{policy=\"halb\"} 1010\nproxy_halb_fallback_total 501\n"), nil
		})
		sources := WorkerSources{metrics: &http.Client{Transport: metrics, Timeout: workerRequestTimeout}}
		done := make(chan error, 1)
		go func() { done <- sources.Capture(measuring, path, true) }()
		synctest.Wait()
		finish()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	data, err := os.ReadFile(filepath.Join(dir, "fallback.json"))
	if err != nil {
		t.Fatal(err)
	}
	var capture fallbackCapture
	if err := json.Unmarshal(data, &capture); err != nil {
		t.Fatal(err)
	}
	if capture.Start != (fallbackSnapshot{Decisions: 1000, Fallbacks: 500}) || capture.End != (fallbackSnapshot{Decisions: 1010, Fallbacks: 501}) {
		t.Fatalf("fallback snapshots = %+v, want start 1000/500 and end 1010/501", capture)
	}

	env := testEnvironment()
	env.Load.Policy, env.Load.Target = "halb", "http://proxy:8080"
	envData, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	summaryData, err := json.Marshal(struct{ Metrics metrics }{testSummary("10", "10", "0")})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"env.json":     envData,
		"k6.log":       []byte(MeasureStart + "\n"),
		"services.log": []byte("services ready\n"),
		"summary.json": summaryData,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	csvPath := filepath.Join(dir, "runs.csv")
	if _, err := Write(dir, csvPath, "", false, false); err != nil {
		t.Fatal(err)
	}
	checksData, err := os.ReadFile(filepath.Join(dir, "checks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var result checks
	if err := json.Unmarshal(checksData, &result); err != nil {
		t.Fatal(err)
	}
	if result.FallbackRate != 0.1 {
		t.Fatalf("checks fallback_rate = %v, want 0.1", result.FallbackRate)
	}
	csvFile, err := os.Open(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	defer csvFile.Close()
	rows, err := csv.NewReader(csvFile).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1][16] != "0.1" {
		t.Fatalf("CSV fallback_rate row = %v, want 0.1", rows)
	}
}

func TestWorkerCaptureTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workers.json")
	synctest.Test(t, func(t *testing.T) {
		hung := captureTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		client := &http.Client{Transport: hung, Timeout: workerRequestTimeout}
		measuring, finish := context.WithTimeout(context.Background(), workerRequestTimeout)
		defer finish()
		sources := WorkerSources{engine: client, metrics: client, ids: map[string]string{"worker1": "id"}}
		if err := sources.Capture(measuring, path); err != nil {
			t.Fatal(err)
		}
	})
	data, err := os.ReadFile(path)
	if err != nil || strings.Count(string(data), `"unavailable"`) != 12 {
		t.Fatalf("workers.json = %s (%v)", data, err)
	}
}

func TestFindWorkersUsesDockerUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "pb47-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "d.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/containers/json" || req.URL.Query().Get("filters") != `{"label":["com.docker.compose.project=cloudadapt"]}` {
			t.Errorf("unexpected container lookup %s", req.URL)
		}
		_, _ = io.WriteString(w, `[
			{"Id":"actual-container-id","Labels":{"com.docker.compose.service":"worker1","com.docker.compose.oneoff":"False"}},
			{"Id":"one-off-id","Labels":{"com.docker.compose.service":"worker1","com.docker.compose.oneoff":"True"}}
		]`)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	sources := FindWorkers(context.Background())
	if sources.ids["worker1"] != "actual-container-id" {
		t.Errorf("container IDs: %v", sources.ids)
	}
	if sources.engine != nil {
		sources.engine.CloseIdleConnections()
	}
}

func TestReadKillEventTimeStopsAtFirstKill(t *testing.T) {
	const wantNano = 1797501620123456789
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"Action":"kill","timeNano":1797501620123456789}`+"\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	got, err := readKillEventTime(ctx, server.Client(), server.URL, "cid-1", 1797501615, 1797501625)
	if err != nil {
		t.Fatalf("readKillEventTime error = %v", err)
	}
	if got.UnixNano() != wantNano {
		t.Fatalf("got %d, want %d", got.UnixNano(), wantNano)
	}
}
