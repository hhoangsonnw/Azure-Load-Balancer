package labui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const metricFixture = `# HELP proxy_backend_state Readiness state.
proxy_backend_state{backend="worker1"} 2
proxy_backend_state{backend="worker2"} 1
proxy_backend_state{backend="worker3"} 0
proxy_requests_total{backend="worker1",class="light",code="aborted"} 1
proxy_requests_total{backend="worker2",class="cpu",code="200"} 3
proxy_requests_total{backend="none",class="light",code="503"} 4
proxy_routing_decisions_total{backend="worker1",class="light",policy="rr"} 2
proxy_request_duration_seconds_sum{backend="worker1",class="light"} 0.021
proxy_request_duration_seconds_count{backend="worker1",class="light"} 2
`

func TestLabUIStateShape(t *testing.T) {
	when := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	full := state{
		Ownership: ownership{Held: true}, ReadAt: &when,
		Proxy:      proxyState{new("running"), new("rr"), new(false), new("lab"), new(true), new(10), new(0.0)},
		Traffic:    trafficState{new(0), new("mixed"), new(uint64(0)), new(uint64(0)), new(uint64(0)), new(uint64(0))},
		Workers:    [3]workerState{{"worker1", new("running"), new("healthy"), new(false), new("full"), new("none"), nil, new(false), new("off"), new("yes"), new(""), new(0.0), new(3.0), nil, nil, new(0.0)}, {Name: "worker2"}, {Name: "worker3"}},
		Events:     []event{{Time: when, Source: "proxy", Text: "worker2 set aside"}},
		Monitoring: monitoring{new(true), new(true)}, ResetNeeded: new(false),
	}
	const emptyWorker = `{"name":"%s","process":null,"readiness":null,"not_ready_set":null,"capacity":null,"fault_mode":null,"delay_ms":null,
		"fault_active":null,"passive":null,"gets":null,"gets_reason":null,"routed":null,"new_routed":null,"share":null,"avg_ms":null,"errors":null}`
	const readGolden = `{
		"ownership":{"held":true,"problem":"","detail":""},"read_at":"2026-12-08T10:00:00Z","busy":"","last_error":"",
		"proxy":{"process":"running","policy":"rr","passive":false,"config":"lab","metrics_ok":true,"window_s":10,"unrouted_errors":0},
		"traffic":{"rate":0,"mix":"mixed","sent":0,"ok":0,"failed":0,"skipped":0},
		"workers":[{"name":"worker1","process":"running","readiness":"healthy","not_ready_set":false,"capacity":"full","fault_mode":"none",
		"delay_ms":null,"fault_active":false,"passive":"off","gets":"yes","gets_reason":"","routed":0,"new_routed":3,"share":null,"avg_ms":null,"errors":0},%s,%s],
		"events":[{"time":"2026-12-08T10:00:00Z","source":"proxy","text":"worker2 set aside"}],
		"monitoring":{"grafana":true,"prometheus":true},"reset_needed":false}`
	const unreadGolden = `{
		"ownership":{"held":false,"problem":"docker_unavailable","detail":"Docker unavailable."},"read_at":null,"busy":"","last_error":"",
		"proxy":{"process":null,"policy":null,"passive":null,"config":null,"metrics_ok":null,"window_s":null,"unrouted_errors":null},
		"traffic":{"rate":null,"mix":null,"sent":null,"ok":null,"failed":null,"skipped":null},
		"workers":[%s,%s,%s],"events":[],"monitoring":{"grafana":null,"prometheus":null},"reset_needed":null}`
	e2, e3 := fmt.Sprintf(emptyWorker, "worker2"), fmt.Sprintf(emptyWorker, "worker3")
	for _, tc := range []struct {
		name   string
		state  state
		golden string
	}{
		{"normal", full, fmt.Sprintf(readGolden, e2, e3)},
		{"unread", unread(ownership{Problem: "docker_unavailable", Detail: "Docker unavailable."}), fmt.Sprintf(unreadGolden, fmt.Sprintf(emptyWorker, "worker1"), e2, e3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Server{hostPort: "18090", current: tc.state}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/api/state", nil)
			r.Host = "localhost:18090"
			s.ServeHTTP(w, r)
			var compact bytes.Buffer
			if err := json.Compact(&compact, []byte(tc.golden)); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(w.Body.String()); got != compact.String() {
				t.Fatalf("state\ngot  %s\nwant %s", got, &compact)
			}
		})
	}
}

func TestLabUIStateUnread(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	if !s.current.Ownership.Held || s.current.Proxy.MetricsOK == nil || !*s.current.Proxy.MetricsOK ||
		s.current.ResetNeeded == nil || *s.current.ResetNeeded || *s.current.Workers[1].Readiness != "recovering" ||
		*s.current.Workers[2].Gets != "no" || *s.current.Monitoring.Prometheus {
		t.Fatalf("initial sample: %+v", s.current)
	}
	s.sample(t.Context())
	if s.current.Workers[0].Routed == nil || *s.current.Workers[0].Routed != 0 ||
		s.current.Workers[0].Share != nil || s.current.Workers[0].AvgMS != nil {
		t.Fatalf("flat metrics: %+v", s.current.Workers[0])
	}
	transport := s.lab.client.Transport
	s.lab.client.Transport = fakeTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("metrics unavailable")
	})
	s.sample(t.Context())
	got := s.current
	if got.Proxy.MetricsOK == nil || *got.Proxy.MetricsOK || got.Proxy.UnroutedErrors != nil ||
		got.Workers[0].Routed != nil || got.Workers[0].NewRouted != nil || got.Workers[0].Gets != nil || got.Workers[0].Readiness != nil ||
		got.Proxy.Process == nil {
		t.Fatalf("failed scrape leaked values: %+v", got)
	}
	s.lab.client.Transport = transport
	s.sample(t.Context())
	if s.current.Workers[0].Routed != nil || s.current.Workers[0].NewRouted != nil {
		t.Fatal("metrics bridged an unread scrape")
	}
	s.sample(t.Context())
	var p container
	path := filepath.Join(f.home, dockerName("proxy")+".json")
	if err := json.Unmarshal([]byte(read(t, path)), &p); err != nil {
		t.Fatal(err)
	}
	p.State.StartedAt = p.State.StartedAt.Add(time.Second)
	next, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	put(t, path, string(next)+"\n")
	s.sample(t.Context())
	if s.current.Workers[0].Routed != nil || s.current.Workers[0].NewRouted != nil {
		t.Fatal("proxy restart retained the old metrics window")
	}
	put(t, filepath.Join(f.home, "unavailable"), "")
	s.sample(t.Context())
	got = s.current
	if got.Ownership.Problem != "docker_unavailable" || got.Ownership.Held || got.ResetNeeded != nil ||
		got.Proxy.Process != nil || got.Proxy.MetricsOK != nil || got.Workers[0].Process != nil || got.Monitoring.Grafana != nil {
		t.Fatalf("failed Docker read leaked values: %+v", got)
	}
	calls := read(t, filepath.Join(f.home, "calls"))
	assertOperation(t, s, "worker", `{"worker":"worker1","action":"start"}`, 409, "Could not read Docker")
	if later := read(t, filepath.Join(f.home, "calls")); later != calls {
		t.Fatal("Docker called without ownership")
	}
}

func TestLabUIProxyLogCatchUp(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	f.setContainer(t, "proxy", "running", frozenConfig("rr", true), "", 0)
	if own := s.lab.acquire(); !own.Held {
		t.Fatal(own)
	}
	docker := filepath.Join(f.home, "docker")
	if err := os.Rename(docker, docker+"-base"); err != nil {
		t.Fatal(err)
	}
	put(t, docker, `#!/bin/sh
set -eu
for service do :; done
if [ "$1" != logs ] || [ "$service" != cloudadapt-proxy-1 ]; then
  exec "$HOME/docker-base" "$@"
fi
since=$4
printf '%s\n' "$*" >> "$HOME/proxy-calls"
if [ "$#" -eq 5 ] && [ -f "$HOME/slow" ]; then exec sleep 5; fi
if [ "$#" -eq 5 ]; then
  cat "$HOME/proxy-stream"
else
  test "$5" = --tail
  tail -n "$6" "$HOME/proxy-stream"
fi | awk -v since="$since" '
  $2 >= since { started=1 }
  started && $1=="out" { print substr($0,5); fflush() }
  started && $1=="err" { print substr($0,5) > "/dev/stderr"; fflush() }
'
`)
	stream := filepath.Join(f.home, "proxy-stream")
	slow := filepath.Join(f.home, "slow")
	ejection := `err 2026-12-08T10:00:01Z {"event":"ejected","backend":"worker2","time":"2026-12-08T10:00:01Z","seq":1}` + "\n"
	closed := `err 2026-12-08T10:00:02Z {"event":"closed","backend":"worker1","time":"2026-12-08T10:00:02Z","seq":2}` + "\n"
	put(t, slow, "")
	put(t, stream, ejection+strings.Repeat("out 2026-12-08T10:00:03Z assignment\n", maxRate)+closed+
		"out 2026-12-08T10:00:04Z "+strings.Repeat("x", 128*1024)+"\n")
	put(t, filepath.Join(f.home, dockerName("worker1")+".logs"), "2026-12-08T10:00:01Z readiness fault set=true\n")

	s.sample(t.Context())
	if got, w := s.current.Proxy, s.current.Workers[0]; got.MetricsOK == nil || !*got.MetricsOK ||
		w.Readiness == nil || w.NotReadySet == nil || !*w.NotReadySet || w.FaultActive == nil || *w.FaultActive {
		t.Fatalf("slow proxy logs starved metrics or worker logs: proxy %+v, worker %+v", got, w)
	}

	s.sample(t.Context())
	initial := s.current
	if w := initial.Workers[0]; w.Routed == nil || w.Gets == nil || *w.Gets != "yes" ||
		initial.Workers[1].Passive != nil || len(initial.Events) != 2 {
		t.Fatalf("catch-up must preserve known facts and leave missing passive history unknown: %+v", initial)
	}

	// Docker uses --since as a position in its combined logfile. This stderr
	// event arrives after the stdout anchor despite having an older timestamp.
	late := `err 2026-12-08T10:00:03Z {"event":"ejected","backend":"worker1","time":"2026-12-08T10:00:03Z","seq":3}` + "\n"
	put(t, stream, read(t, stream)+late)
	s.sample(t.Context())
	s.sample(t.Context())
	if got := s.current.Events; len(got) != 3 || got[2].Text != "worker1 set aside" {
		t.Fatalf("late stderr event missing or duplicated at the same anchor: %+v", got)
	}

	burst := `err 2026-12-08T10:00:04Z {"event":"closed","backend":"worker1","time":"2026-12-08T10:00:04Z","seq":4}` + "\n"
	put(t, stream, read(t, stream)+burst+strings.Repeat("out 2026-12-08T10:00:05Z assignment\n", maxRate+1))
	s.sample(t.Context())
	s.sample(t.Context())
	if got := s.current.Events; len(got) != 4 || got[3].Text != "worker1 returned to normal" {
		t.Fatalf("stderr event missing or duplicated after a burst: %+v", got)
	}
	calls := read(t, filepath.Join(f.home, "proxy-calls"))
	for _, want := range []string{"--since 2026-12-08T10:00:04Z", "--since 2026-12-08T10:00:05Z"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("proxy cursor did not advance to %s:\n%s", want, calls)
		}
	}

	t.Run("assignments disabled", func(t *testing.T) {
		containers, monitor, own := s.lab.inspect(t.Context())
		if !own.Held {
			t.Fatal(own)
		}
		p := containers["proxy"]
		p.Cmd = []string{"-policy", "rr", "-assignment-log=false"}
		containers["proxy"] = p
		put(t, stream, ejection+closed)
		path := filepath.Join(f.home, "proxy-calls")
		put(t, path, "")
		var restarted tracker
		restarted.observe(t.Context(), &s.lab, containers, monitor)
		if err := os.Remove(slow); err != nil {
			t.Fatal(err)
		}
		got := restarted.observe(t.Context(), &s.lab, containers, monitor)
		if p := got.Workers[1].Passive; p == nil || *p != "set_aside" || strings.Contains(read(t, path), "--tail") {
			t.Fatalf("helper restart must read the entire passive history when assignments are disabled: %+v", got)
		}
	})
}

func TestLabUITimelineSurvivesRestarts(t *testing.T) {
	f := newFakeLab(t)
	l := &f.server.lab
	if own := l.acquire(); !own.Held {
		t.Fatal(own)
	}
	f.setContainer(t, "proxy", "running", frozenConfig("rr", true), "", 0)
	containers, monitor, own := l.inspect(t.Context())
	if !own.Held {
		t.Fatal(own)
	}
	writeLogs := func(service, logs string) {
		t.Helper()
		put(t, filepath.Join(f.home, dockerName(service)+".logs"), logs)
	}
	restart := func(service string) {
		c := containers[service]
		c.State.StartedAt = c.State.StartedAt.Add(time.Minute)
		containers[service] = c
	}
	writeLogs("proxy", `2026-12-08T10:00:01Z {"event":"ejected","backend":"worker1","time":"2026-12-08T10:00:01Z","seq":9}
`)
	writeLogs("worker1", `2026-12-08T10:00:02Z readiness fault set=true
2026-12-08T10:00:02Z {"event":"workload_fault_activate"}
`)
	var tr tracker
	before := tr.observe(t.Context(), l, containers, monitor)
	w := before.Workers[0]
	if len(before.Events) != 3 || w.Passive == nil || *w.Passive != "set_aside" ||
		w.NotReadySet == nil || !*w.NotReadySet || w.FaultActive == nil || !*w.FaultActive {
		t.Fatalf("initial events %v, worker %+v", before.Events, w)
	}
	restart("proxy")
	writeLogs("proxy", `2026-12-08T10:01:01Z {"event":"ejection_blocked","backend":"worker1","time":"2026-12-08T10:01:01Z","seq":1}
`)
	afterProxy := tr.observe(t.Context(), l, containers, monitor)
	if w := afterProxy.Workers[0]; w.Passive == nil || *w.Passive != "normal" {
		t.Fatalf("proxy restart did not clear passive mode: %+v", w)
	}
	restart("worker1")
	// A stop/start can leave the previous process's logs in the same container.
	afterWorker := tr.observe(t.Context(), l, containers, monitor)
	if w := afterWorker.Workers[0]; w.NotReadySet == nil || *w.NotReadySet || w.FaultActive == nil || *w.FaultActive {
		t.Fatalf("worker restart did not clear readiness setting and workload fault: %+v", w)
	}
	next := tr.observe(t.Context(), l, containers, monitor)
	for _, observed := range []state{afterProxy, afterWorker, next} {
		got := observed.Events
		if len(got) != 4 || !slices.Equal(got[:3], before.Events) || got[3].Text != "worker1 was not set aside because the limit of set-aside workers was already reached" {
			t.Fatalf("expected the previous events followed by one new proxy event, got %v", got)
		}
	}
}

func TestLabUICollapsesConsecutiveBlockedEjections(t *testing.T) {
	f := newFakeLab(t)
	l := &f.server.lab
	if own := l.acquire(); !own.Held {
		t.Fatal(own)
	}
	f.setContainer(t, "proxy", "running", frozenConfig("rr", true), "", 0)
	containers, monitor, own := l.inspect(t.Context())
	if !own.Held {
		t.Fatal(own)
	}
	proxyLogs := filepath.Join(f.home, dockerName("proxy")+".logs")
	first := `2026-12-08T10:00:01Z {"event":"ejection_blocked","backend":"worker3","time":"2026-12-08T10:00:01Z","seq":1}
2026-12-08T10:00:02Z {"event":"ejection_blocked","backend":"worker3","time":"2026-12-08T10:00:02Z","seq":2}
`
	put(t, proxyLogs, first)
	put(t, filepath.Join(f.home, dockerName("worker3")+".logs"), "2026-12-08T10:00:02Z readiness fault set=true\n")

	var tr tracker
	before := tr.observe(t.Context(), l, containers, monitor)
	put(t, proxyLogs, first+`2026-12-08T10:00:03Z {"event":"ejection_blocked","backend":"worker3","time":"2026-12-08T10:00:03Z","seq":3}
2026-12-08T10:00:04Z {"event":"readiness_changed","backend":"worker2","time":"2026-12-08T10:00:04Z","seq":4}
2026-12-08T10:00:05Z {"event":"readiness_changed","backend":"worker2","time":"2026-12-08T10:00:05Z","seq":5}
2026-12-08T10:00:06Z {"event":"ejection_blocked","backend":"worker3","time":"2026-12-08T10:00:06Z","seq":6}
2026-12-08T10:00:07Z {"event":"ejection_blocked","backend":"worker2","time":"2026-12-08T10:00:07Z","seq":7}
2026-12-08T10:00:08Z {"event":"ejection_blocked","backend":"worker3","time":"2026-12-08T10:00:08Z","seq":8}
2026-12-08T10:00:09Z {"event":"outcome_ignored","backend":"worker3","time":"2026-12-08T10:00:09Z","seq":9}
2026-12-08T10:00:10Z {"event":"ejection_blocked","backend":"worker3","time":"2026-12-08T10:00:10Z","seq":10}
`)
	after := tr.observe(t.Context(), l, containers, monitor)
	const blocked = " was not set aside because the limit of set-aside workers was already reached"
	timeline := func(events []event) []string {
		var lines []string
		for _, e := range events {
			lines = append(lines, e.Time.Format(time.TimeOnly)+" "+e.Text)
		}
		return lines
	}
	want := []string{
		"10:00:01 worker3" + blocked,
		"10:00:02 Readiness fault set",
		"10:00:04 worker2 readiness changed",
		"10:00:05 worker2 readiness changed",
		"10:00:06 worker3" + blocked,
		"10:00:07 worker2" + blocked,
		"10:00:08 worker3" + blocked,
		"10:00:10 worker3" + blocked,
	}
	if got := timeline(after.Events); !slices.Equal(got, want) {
		t.Fatalf("timeline = %q, want %q", got, want)
	}
	if got := timeline(before.Events); !slices.Equal(got, want[:2]) {
		t.Fatalf("first timeline = %q, want %q", got, want[:2])
	}
}

func TestLabUIBlockedEjectionRunSurvivesLateLogAndTimelineCap(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	blocked := func(seq uint64) passiveEvent {
		return passiveEvent{Event: "ejection_blocked", Backend: "worker3", Seq: seq, Time: start.Add(time.Duration(seq) * time.Second)}
	}
	var tr tracker
	tr.trackPassive([]passiveEvent{blocked(1), blocked(3)})
	tr.orderEvents()
	if len(tr.events) != 2 {
		t.Fatalf("expected two entries with a missing sequence, got %v", tr.events)
	}
	tr.trackPassive([]passiveEvent{blocked(2)})
	tr.orderEvents()
	if len(tr.events) != 1 || !tr.events[0].Time.Equal(blocked(1).Time) {
		t.Fatalf("expected the late entry to join the run at its first time, got %v", tr.events)
	}

	for range maxRate {
		tr.events = append(tr.events, event{Time: blocked(4).Time, Source: "worker1"})
	}
	tr.orderEvents()
	tr.trackPassive([]passiveEvent{blocked(4)})
	tr.orderEvents()
	for _, e := range tr.events {
		if e.Source == "proxy" {
			t.Fatalf("continuation of a trimmed run reappeared: %v", e)
		}
	}
}

func TestLabUITimelineCap(t *testing.T) {
	var tr tracker
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	for i := range maxRate + 1 {
		tr.events = append(tr.events, event{Time: start.Add(time.Duration(i) * time.Second), Source: "worker1"})
	}
	tr.orderEvents()
	if len(tr.events) != maxRate {
		t.Fatalf("got %d events, want %d", len(tr.events), maxRate)
	}
	if got := tr.events[0].Time; !got.Equal(start.Add(time.Second)) {
		t.Fatalf("oldest retained event at %v, want %v", got, start.Add(time.Second))
	}
}

func TestLabUIReadinessEvents(t *testing.T) {
	for _, tc := range []struct{ name, field, want string }{
		{"passed", `,"ready":true`, "worker2 passed its readiness check"},
		{"failed", `,"ready":false`, "worker2 failed its readiness check"},
		{"unknown", "", "worker2 readiness changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entry passiveEvent
			raw := `{"event":"readiness_changed","backend":"worker2","time":"2026-12-08T10:00:00Z","seq":1` + tc.field + "}"
			if err := json.Unmarshal([]byte(raw), &entry); err != nil {
				t.Fatal(err)
			}
			var tr tracker
			tr.trackPassive([]passiveEvent{entry})
			if len(tr.events) != 1 || tr.events[0].Text != tc.want {
				t.Fatalf("got %v, want %q", tr.events, tc.want)
			}
		})
	}
}

func TestLabUIRetryShowsOneEventPerProbe(t *testing.T) {
	var tr tracker
	when := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	tr.trackPassive([]passiveEvent{{Event: "half_open", Backend: "worker2", Time: when, Seq: 1}})
	if got := tr.passive[1].mode; got != "being_tried" {
		t.Fatalf("half-open mode = %q, want being_tried", got)
	}
	tr.trackPassive([]passiveEvent{
		{Event: "probe_start", Backend: "worker2", Time: when, Seq: 2},
		{Event: "probe_result", Backend: "worker2", Outcome: "client", Time: when, Seq: 3},
		{Event: "probe_start", Backend: "worker2", Time: when, Seq: 4},
	})
	var got []string
	for _, e := range tr.events {
		got = append(got, e.Text)
	}
	want := []string{"worker2 being tried", "worker2 test request incomplete", "worker2 being tried"}
	if !slices.Equal(got, want) || tr.passive[1].seq != 4 {
		t.Fatalf("events %q, mode %+v; want events %q and mode at sequence 4", got, tr.passive[1], want)
	}
}

func TestLabUIGetsReasons(t *testing.T) {
	for _, tc := range []struct {
		name               string
		process, readiness *string
		passive, peer      string
		gets, reason       string
	}{
		{"stopped", new("stopped"), new("unhealthy"), "off", "normal", "no", "Stopped."},
		{"stopped with unread readiness", new("stopped"), nil, "off", "normal", "", "Stopped."},
		{"unhealthy", new("running"), new("unhealthy"), "off", "normal", "no", "Not ready: the proxy's readiness check fails."},
		{"test request", new("running"), new("healthy"), "being_tried", "normal", "test_only", "The proxy sends one passive health test request at a time."},
		{"fail open", new("running"), new("healthy"), "set_aside", "set_aside", "fail_open", "No ready worker is available for normal routing."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := state{Workers: [3]workerState{
				{Process: tc.process, Readiness: tc.readiness, Passive: new(tc.passive)},
				{Readiness: new("healthy"), Passive: new(tc.peer)},
				{Readiness: new("unhealthy")},
			}}
			deriveGets(&s, [3]passiveWorker{}, time.Time{}, 0)
			w := s.Workers[0]
			if tc.gets == "" && w.Gets != nil || tc.gets != "" && (w.Gets == nil || *w.Gets != tc.gets) {
				t.Fatalf("routing status = %v, want %q", w.Gets, tc.gets)
			}
			if w.GetsReason == nil || *w.GetsReason != tc.reason {
				t.Fatalf("routing reason = %v, want %q", w.GetsReason, tc.reason)
			}
		})
	}
}

func TestLabUIStateWindow(t *testing.T) {
	first, err := parseMetrics(strings.NewReader(metricFixture))
	if err != nil {
		t.Fatal(err)
	}
	first.at = time.Now()
	nextScrape := first
	nextScrape.at = first.at.Add(time.Second)
	nextScrape.workers[0] = counters{routed: 8, errors: 3, duration: .051, completed: 5}
	nextScrape.workers[1].routed = 2
	nextScrape.unrouted++
	var tr tracker
	next := unread(ownership{})
	tr.recordMetrics(&next, first)
	tr.recordMetrics(&next, nextScrape)
	w := next.Workers[0]
	if *w.Routed != 6 || *w.Share != .75 || *w.Errors != 2 || *next.Proxy.UnroutedErrors != 1 ||
		*w.AvgMS < 9.99 || *w.AvgMS > 10.01 {
		t.Fatalf("bad delta: %+v, avg %g ms", w, *w.AvgMS)
	}
}

func TestLabUIOpsOwnership(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	path, err := lablock.Path()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lablock.Acquire(path, lablock.Info{Kind: "measured run", PID: 42})
	if err != nil {
		t.Fatal(err)
	}
	assertOperation(t, s, "retry", "{}", 409, "measured run")
	if read(t, filepath.Join(f.home, "calls")) != "" {
		t.Fatal("lock conflict contacted Docker")
	}
	lock.Close()
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	path = filepath.Join(f.home, "ps")
	present := read(t, path)
	put(t, path, present+"k6\trunning\n")
	assertOperation(t, s, "reset", `{"confirm":true}`, 409, "k6 container")
	if s.lab.lock != nil || s.current.Ownership.Problem != "conflict" {
		t.Fatal("k6 did not revoke ownership")
	}
	containerPath := filepath.Join(f.home, dockerName("worker3")+".json")
	original := read(t, containerPath)
	put(t, path, present)
	put(t, containerPath, strings.ReplaceAll(original, f.root+"/deploy", "/different/checkout/deploy"))
	assertOperation(t, s, "retry", "{}", 409, "different checkout")
	if s.lab.lock != nil || s.current.Ownership.Problem != "other_checkout" {
		t.Fatal("foreign checkout did not refuse ownership")
	}
}

func TestLabUIGetsMatchesRouter(t *testing.T) {
	const cooldown = 100 * time.Millisecond
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	var backends []*router.Backend
	for _, name := range workers {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Test-Worker", name)
			if name == "worker1" {
				w.WriteHeader(int(status.Load()))
			}
		}))
		t.Cleanup(backend.Close)
		endpoint, err := url.Parse(backend.URL)
		if err != nil {
			t.Fatal(err)
		}
		backends = append(backends, &router.Backend{Name: name, URL: endpoint, Weight: 1})
	}
	reg := router.NewRegistry(backends)
	next := unread(ownership{})
	eligible := func(name string, ready bool) {
		t.Helper()
		if err := reg.SetEligible(name, ready); err != nil {
			t.Fatal(err)
		}
		for i := range next.Workers {
			if next.Workers[i].Name == name {
				next.Workers[i].Readiness = new("unhealthy")
				if ready {
					next.Workers[i].Readiness = new("recovering")
				}
			}
		}
	}
	for _, name := range workers {
		eligible(name, true)
	}
	var tr tracker
	var pending []passiveEvent
	proxy := router.NewProxy(router.Config{
		Backends: backends, Routes: router.Routes{"/light": router.ClassLight},
		PassiveHealth: &router.PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: cooldown.Milliseconds(), MaxEjected: 2},
	}, reg, new(router.RoundRobin), router.WithPassiveEvents(func(e router.PassiveEvent) {
		if e.Outcome.Backend == nil {
			return
		}
		outcome := map[router.OutcomeKind]string{router.OutcomeSuccess: "success", router.OutcomeBackendFailure: "backend_failure", router.OutcomeClient: "client"}
		pending = append(pending, passiveEvent{Event: string(e.Kind), Backend: e.Outcome.Backend.Name, Outcome: outcome[e.Outcome.Kind], Time: e.Time, Seq: e.Seq})
	}))
	request := func() string {
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, httptest.NewRequest("GET", "/light", nil))
		tr.trackPassive(pending)
		pending = nil
		return w.Header().Get("X-Test-Worker")
	}
	check := func(now time.Time, want string) {
		t.Helper()
		for i, p := range tr.passive {
			mode := p.mode
			if mode == "" {
				mode = "normal"
			}
			next.Workers[i].Passive = new(mode)
		}
		deriveGets(&next, tr.passive, now, cooldown)
		if got := next.Workers[0].Gets; got == nil || *got != want {
			t.Fatalf("worker1: gets %v, want %s", got, want)
		}
	}
	check(time.Now(), "yes")
	if got := request(); got != "worker1" {
		t.Fatalf("initial round robin chose %s", got)
	}
	first := tr.passive[0].since
	check(first, "no")
	if got := request(); got == "worker1" || got == "" {
		t.Fatalf("ejected worker served traffic: %s", got)
	}
	eligible("worker2", false)
	eligible("worker3", false)
	check(first, "fail_open")
	if got := request(); got != "worker1" {
		t.Fatalf("fail-open chose %s", got)
	}
	eligible("worker2", true)
	check(first.Add(cooldown), "test_only")
	if tr.passive[0].mode != "set_aside" {
		t.Fatal("cooldown alone fabricated a half-open event")
	}
	time.Sleep(time.Until(first.Add(cooldown)))
	if got := request(); got != "worker1" {
		t.Fatalf("probe chose %s", got)
	}
	second := tr.passive[0].since
	if !second.After(first) {
		t.Fatal("failed probe did not restart cooldown")
	}
	check(second, "no")
	// A 4xx is classified as a client outcome and leaves the recovery probe half-open.
	status.Store(http.StatusBadRequest)
	time.Sleep(time.Until(second.Add(cooldown)))
	if got := request(); got != "worker1" {
		t.Fatalf("recovery probe chose %s", got)
	}
	check(time.Now(), "test_only")
	status.Store(http.StatusOK)
	if got := request(); got != "worker1" {
		t.Fatalf("half-open worker was not retried: %s", got)
	}
	check(time.Now(), "yes")
}
