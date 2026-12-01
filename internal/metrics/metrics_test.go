package metrics_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/metrics"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

// startProxy serves the instrumented proxy over one eligible backend "a"; "b" is configured but not eligible.
func startProxy(t *testing.T, assignments *slog.Logger, upstream http.HandlerFunc) *httptest.Server {
	t.Helper()
	if upstream == nil {
		upstream = func(http.ResponseWriter, *http.Request) {}
	}
	backend := httptest.NewServer(upstream)
	t.Cleanup(backend.Close)
	cfg, err := router.LoadConfig(strings.NewReader(`{
		"backends": [{"name": "a", "url": "` + backend.URL + `"}, {"name": "b", "url": "` + backend.URL + `"}],
		"routes": {"/light": "light", "/cpu": "cpu", "/io": "io"},
		"server": {"read_header_timeout_ms": 5000, "read_timeout_ms": 10000, "write_timeout_ms": 30000,
			"idle_timeout_ms": 60000, "max_request_bytes": 4},
		"transport": {"dial_timeout_ms": 1000, "response_header_timeout_ms": 10000,
			"idle_conn_timeout_ms": 30000, "max_idle_conns_per_host": 2}}`))
	if err != nil {
		t.Fatal(err)
	}
	registry := router.NewRegistry(cfg.Backends)
	if err := registry.SetEligible("a", true); err != nil {
		t.Fatal(err)
	}
	status := func(name string) (health.State, time.Time, bool) {
		if name == "a" {
			return health.Healthy, time.Time{}, true
		}
		return health.Unhealthy, time.Time{}, true
	}
	m := metrics.New(cfg, status, "rr", assignments)
	proxy := router.NewProxy(cfg, registry, new(router.RoundRobin), router.WithAssignmentObserver(m.Assigned))
	server := httptest.NewServer(m.Handler(proxy))
	t.Cleanup(server.Close)
	return server
}

// fresh opens a connection per request, so the client never resends a cut one.
var fresh = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := fresh.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body) // A cut reply is expected in one case.
	return res.StatusCode, string(body)
}

// AC-19: request rate, latency, errors, routing decisions and backend state are
// exported, and each assignment is recorded with its backend and time.
func TestProxyMetrics(t *testing.T) {
	var log bytes.Buffer
	server := startProxy(t, slog.New(slog.NewJSONHandler(&log, nil)), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cpu":
			w.WriteHeader(http.StatusInternalServerError)
		case "/io": // Promise 10 bytes, send 3, close.
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nabc")
			buffered.Flush()
		}
	})

	before := time.Now()
	for path, want := range map[string]int{"/light": 200, "/cpu": 500, "/nope": 404} {
		if status, _ := get(t, server.URL+path); status != want {
			t.Fatalf("%s = %d, want %d", path, status, want)
		}
	}
	if res, err := fresh.Get(server.URL + "/io"); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	res, err := fresh.Post(server.URL+"/light", "text/plain", strings.NewReader("12345"))
	if err != nil || res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %v, %v", res, err)
	}
	res.Body.Close()
	time.Sleep(50 * time.Millisecond) // The aborted handler records as it unwinds.

	status, text := get(t, server.URL+"/metrics")
	if status != http.StatusOK {
		t.Fatalf("/metrics = %d", status)
	}
	for _, want := range []string{
		`proxy_requests_total{backend="a",class="light",code="200"} 1`,
		`proxy_requests_total{backend="a",class="cpu",code="500"} 1`,
		`proxy_requests_total{backend="a",class="io",code="aborted"} 1`,
		`proxy_requests_total{backend="none",class="none",code="404"} 1`,
		`proxy_requests_total{backend="none",class="light",code="413"} 1`,
		`proxy_request_duration_seconds_count{backend="a",class="light"} 1`,
		`proxy_routing_decisions_total{backend="a",class="light",policy="rr"} 1`,
		`proxy_backend_state{backend="a"} 2`,
		`proxy_backend_state{backend="b"} 0`,
		`go_goroutines`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if strings.Contains(text, `class="none",code="200"`) {
		t.Error("the metrics request was counted as a proxied request")
	}

	assigned := map[string]int{}
	for lines := bufio.NewScanner(&log); lines.Scan(); {
		var line struct {
			Msg, Backend, Class, Policy string
			AssignedAt                  time.Time `json:"assigned_at"`
		}
		if err := json.Unmarshal(lines.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", lines.Text(), err)
		}
		if line.Msg != "assignment" || line.Backend != "a" || line.Policy != "rr" ||
			line.AssignedAt.Before(before) || line.AssignedAt.After(time.Now()) {
			t.Errorf("assignment = %+v", line)
		}
		assigned[line.Class]++
	}
	if len(assigned) != 3 || assigned["light"] != 1 || assigned["cpu"] != 1 || assigned["io"] != 1 {
		t.Errorf("assignments by class = %v, want one each of light, cpu, io", assigned)
	}
}

// With the record switched off nothing is logged, and streaming still flushes.
func TestProxyMetricsKeepsStreaming(t *testing.T) {
	release := make(chan struct{})
	server := startProxy(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(server.URL + "/light")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || line != "first\n" {
		t.Fatalf("first chunk = %q, %v, want it before the reply ends", line, err)
	}
}

// The wrapper must not hide the server's oversized-body handling: after a 413
// for a chunked upload the server still closes the connection.
func TestProxyMetricsKeepsTooLargeClose(t *testing.T) {
	server := startProxy(t, nil, func(http.ResponseWriter, *http.Request) {})
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n12345\r\n0\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge || !res.Close {
		t.Fatalf("reply = %d, close = %v, want 413 with Connection: close", res.StatusCode, res.Close)
	}
}
