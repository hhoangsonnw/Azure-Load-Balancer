package labui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func sandboxHTTPRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/sandbox", strings.NewReader(body))
	r.Host = "localhost:18090"
	r.Header.Set("Origin", "http://"+r.Host)
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestSandboxHTTPContract(t *testing.T) {
	const empty = `{"policy":"halb","scenario":"equal","actions":[]}`
	const prefix = `{"policy":"halb","scenario":"equal","actions":`
	full := prefix + `[{"type":"next","class":"cpu"},{"type":"finish","worker":"worker3"},
		{"type":"fail","worker":"worker1"},{"type":"speed","worker":"worker2","value":"slow"},
		{"type":"cpu","worker":"worker2","value":"none"},{"type":"member","worker":"worker3","value":"out"},
		{"type":"advance"}]}`
	atLimit := prefix + "[" + strings.Repeat(`{"type":"advance"},`, 199) + `{"type":"advance"}]}`
	s := &Server{hostPort: "18090"}
	for _, tc := range []struct {
		name, body string
		steps      int
	}{
		{"empty", empty, 0},
		{"all action types", full, 7},
		{"200 actions", atLimit, 200},
		{"16 KiB", empty + strings.Repeat(" ", 16*1024-len(empty)), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, sandboxHTTPRequest(tc.body))
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" ||
				w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "null") {
				t.Fatalf("response %d %v %s", w.Code, w.Header(), w.Body)
			}
			var view router.SandboxView
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if view.History == nil || len(view.History) != tc.steps ||
				view.Workers[0].Name != "worker1" || view.Workers[2].Name != "worker3" {
				t.Fatalf("invalid view: %+v", view)
			}
			if tc.steps == 7 {
				if view.ClockS != 6 || view.History[0].Picked != "worker3" ||
					view.History[1].Class != router.ClassCPU || view.Workers[1].Speed != "slow" ||
					view.Workers[1].CPU != "none" || view.Workers[2].Member {
					t.Fatalf("invalid replay: %+v", view)
				}
			}
		})
	}
}

func TestSandboxHTTPRefusesInvalidInput(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	const empty = `{"policy":"rr","scenario":"equal","actions":[]}`
	const prefix = `{"policy":"rr","scenario":"equal","actions":`
	actions := func(s string) string { return prefix + s + "}" }
	before := s.current
	for _, tc := range []struct{ name, body string }{
		{"unknown policy", `{"policy":"bogus","scenario":"equal","actions":[]}`},
		{"unknown scenario", `{"policy":"rr","scenario":"bogus","actions":[]}`},
		{"unknown top-level key", `{"policy":"rr","scenario":"equal","actions":[],"extra":true}`},
		{"missing actions", `{"policy":"rr","scenario":"equal"}`},
		{"repeated top-level key", `{"policy":"rr","policy":"halb","scenario":"equal","actions":[]}`},
		{"case-folded repeated key", `{"policy":"rr","Policy":"halb","scenario":"equal","actions":[]}`},
		{"case-variant top-level key", `{"Policy":"rr","scenario":"equal","actions":[]}`},
		{"repeated nested key", actions(`[{"type":"next","class":"light","class":"cpu"}]`)},
		{"escaped repeated nested key", actions(`[{"type":"next","class":"light","cl\u0061ss":"cpu"}]`)},
		{"case-variant nested key", actions(`[{"type":"next","Class":"light"}]`)},
		{"extra key", actions(`[{"type":"next","class":"light","x":null}]`)},
		{"foreign field", actions(`[{"type":"advance","worker":""}]`)},
		{"unexpected empty field", actions(`[{"type":"finish","worker":"worker1","value":""}]`)},
		{"unknown action", actions(`[{"type":"stop"}]`)},
		{"unknown class", actions(`[{"type":"next","class":"other"}]`)},
		{"unknown worker", actions(`[{"type":"fail","worker":"worker4"}]`)},
		{"unknown speed", actions(`[{"type":"speed","worker":"worker1","value":"medium"}]`)},
		{"unknown CPU", actions(`[{"type":"cpu","worker":"worker1","value":"fast"}]`)},
		{"unknown membership", actions(`[{"type":"member","worker":"worker1","value":"up"}]`)},
		{"wrong class type", actions(`[{"type":"next","class":2}]`)},
		{"null class", actions(`[{"type":"next","class":null}]`)},
		{"null worker", actions(`[{"type":"finish","worker":null}]`)},
		{"null value", actions(`[{"type":"member","worker":"worker1","value":null}]`)},
		{"wrong policy type", `{"policy":true,"scenario":"equal","actions":[]}`},
		{"wrong scenario type", `{"policy":"rr","scenario":1,"actions":[]}`},
		{"wrong actions type", actions(`{}`)},
		{"null actions", actions(`null`)},
		{"null step", actions(`[null]`)},
		{"trailing data", empty + " {}"},
		{"more than 200 actions", actions("[" + strings.Repeat(`{"type":"advance"},`, 200) + `{"type":"advance"}]`)},
		{"oversized body", empty + strings.Repeat(" ", 16*1024-len(empty)+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, sandboxHTTPRequest(tc.body))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		change func(*http.Request)
		status int
	}{
		{"foreign Host", func(r *http.Request) { r.Host = "other.invalid" }, http.StatusForbidden},
		{"foreign Origin", func(r *http.Request) { r.Header.Set("Origin", "http://other.invalid") }, http.StatusForbidden},
		{"duplicate Origin", func(r *http.Request) { r.Header.Add("Origin", "http://"+r.Host) }, http.StatusForbidden},
		{"foreign fetch site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden},
		{"wrong method", func(r *http.Request) { r.Method = http.MethodGet }, http.StatusMethodNotAllowed},
		{"wrong content type", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		{"absolute target", func(r *http.Request) { r.RequestURI = "http://" + r.Host + "/api/sandbox" }, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sandboxHTTPRequest(empty)
			tc.change(r)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.status, w.Body)
			}
		})
	}
	if !reflect.DeepEqual(s.current, before) || s.pendingTraffic != nil || read(t, filepath.Join(f.home, "calls")) != "" {
		t.Fatal("invalid requests touched lab state or Docker")
	}
}

func TestSandboxHTTPIsolatedFromLab(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	s.lab.root = filepath.Join(t.TempDir(), "absent lab root")
	const body = `{"policy":"rr","scenario":"equal","actions":[{"type":"next","class":"light"}]}`
	for _, tc := range []struct {
		name    string
		busy    string
		held    bool
		closing bool
	}{
		{"unowned", "", false, false},
		{"busy", "reset", true, false},
		{"shutting down", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.current.Busy, s.current.Ownership.Held, s.closing = tc.busy, tc.held, tc.closing
			before, traffic := s.current, s.traffic.read()
			s.gate.Lock()
			defer s.gate.Unlock()
			s.mu.Lock()
			defer s.mu.Unlock()
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, sandboxHTTPRequest(body))
				response <- w
			}()
			select {
			case w := <-response:
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"picked":"worker1"`) {
					t.Fatalf("status = %d (%s)", w.Code, w.Body)
				}
			case <-time.After(time.Second):
				t.Fatal("sandbox waited on a lab lock")
			}
			if !reflect.DeepEqual(s.current, before) || !reflect.DeepEqual(s.traffic.read(), traffic) ||
				s.pendingTraffic != nil || s.lab.lock != nil || len(s.tracker.window) != 0 ||
				read(t, filepath.Join(f.home, "calls")) != "" {
				t.Fatal("sandbox touched lab state or Docker")
			}
		})
	}
}

func TestNewRoutedUsesAdjacentScrapes(t *testing.T) {
	var tr tracker
	origin := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		label   string
		elapsed time.Duration
		process float64
		routed  [3]float64
		want    []*float64
	}{
		{"first scrape", 0, 1, [3]float64{2, 0, 5}, []*float64{nil, nil, nil}},
		{"second scrape", time.Second, 1, [3]float64{5, 3, 5}, []*float64{new(3.0), new(3.0), new(0.0)}},
		{"third scrape", 2 * time.Second, 1, [3]float64{5, 4, 7}, []*float64{new(0.0), new(1.0), new(2.0)}},
		{"counter reset", 3 * time.Second, 1, [3]float64{3, 4, 9}, []*float64{nil, new(0.0), new(2.0)}},
		{"after reset", 4 * time.Second, 1, [3]float64{5, 4, 9}, []*float64{new(2.0), new(0.0), new(0.0)}},
		{"process restarted", 5 * time.Second, 2, [3]float64{10, 4, 10}, []*float64{nil, nil, nil}},
		{"after restart", 6 * time.Second, 2, [3]float64{11, 4, 10}, []*float64{new(1.0), new(0.0), new(0.0)}},
		{"previous scrape aged out", 17 * time.Second, 2, [3]float64{15, 4, 10}, []*float64{nil, nil, nil}},
	} {
		current := scrape{at: origin.Add(tc.elapsed), start: &tc.process}
		for i, routed := range tc.routed {
			current.workers[i].routed = routed
		}
		next := unread(ownership{})
		tr.recordMetrics(&next, current)
		got := []*float64{next.Workers[0].NewRouted, next.Workers[1].NewRouted, next.Workers[2].NewRouted}
		if !slices.EqualFunc(got, tc.want, func(a, b *float64) bool {
			return a == b || (a != nil && b != nil && *a == *b)
		}) {
			t.Fatalf("%s: new_routed = %+v, want %+v", tc.label, got, tc.want)
		}
		if tc.label == "third scrape" && (next.Workers[0].Routed == nil || *next.Workers[0].Routed != 3) {
			t.Fatalf("rolling total changed: %+v", next.Workers[0])
		}
	}
}

func TestNewRoutedDoesNotBridgeRestartWithoutProcessStartMetric(t *testing.T) {
	var tr tracker
	proxy := container{ID: "proxy"}
	proxy.State.Status = "running"
	proxy.State.StartedAt = time.Unix(1, 0)
	containers := map[string]container{"proxy": proxy}
	body := "process_start_time_seconds 1\n" + metricFixture
	l := lab{client: &http.Client{Transport: fakeTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	tr.observe(t.Context(), &l, containers, monitoring{})

	// Inspect saw the old process. The first scrape of the new process has
	// already passed the old count, but the process collector has no reading.
	body = strings.Replace(metricFixture, `policy="rr"} 2`, `policy="rr"} 3`, 1)
	next := tr.observe(t.Context(), &l, containers, monitoring{})
	if got := next.Workers[0].NewRouted; got != nil {
		t.Fatalf("new_routed = %g across restart without process identity, want null", *got)
	}
}

func TestNewRoutedDoesNotBridgeWhenProcessStartMetricAppears(t *testing.T) {
	var tr tracker
	origin := time.Now()
	previous := scrape{at: origin, workers: [3]counters{{routed: 2}}}
	current := scrape{at: origin.Add(time.Second), start: new(1.0), workers: [3]counters{{routed: 3}}}
	first, next := unread(ownership{}), unread(ownership{})
	tr.recordMetrics(&first, previous)
	tr.recordMetrics(&next, current)
	if got := next.Workers[0].NewRouted; got != nil {
		t.Fatalf("new_routed = %g when process identity appears, want null", *got)
	}
}
