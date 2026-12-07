package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const (
	integrationThreshold = 5
	integrationCooldown  = 2 * time.Second
	integrationRamp      = 100 * time.Millisecond
	integrationHeaders   = 180 * time.Millisecond
	integrationDeadline  = 300 * time.Millisecond
	integrationLightSize = 256
)

type integrationBehavior struct {
	status  int
	delay   time.Duration
	stall   bool
	gate    <-chan struct{}
	entered chan<- struct{}
}

type integrationWorker struct {
	name     string
	server   *httptest.Server
	hits     sync.Map
	unready  atomic.Bool
	behavior atomic.Pointer[integrationBehavior]
}

func (w *integrationWorker) serve(t *testing.T, rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Connection", "close")
	switch r.URL.Path {
	case "/readyz":
		rw.Header().Set("Content-Length", "0")
		if w.unready.Load() {
			rw.WriteHeader(http.StatusServiceUnavailable)
		} else {
			rw.WriteHeader(http.StatusOK)
		}
	case "/light":
		w.hits.Store(r.Header.Get("X-Request-ID"), true)
		b := w.behavior.Load()
		if b != nil {
			if b.status != 0 {
				rw.Header().Set("Content-Length", "0")
				rw.WriteHeader(b.status)
				return
			}
			timer := time.NewTimer(b.delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
			if b.entered != nil {
				close(b.entered)
			}
			if b.gate != nil {
				select {
				case <-b.gate:
				case <-r.Context().Done():
					return
				}
			}
		}
		rw.Header().Set("Content-Length", strconv.Itoa(integrationLightSize))
		if b != nil && b.stall {
			// ReverseProxy streams event responses to the client before the stall.
			rw.Header().Set("Content-Type", "text/event-stream")
			_, _ = rw.Write([]byte{0})
			if err := http.NewResponseController(rw).Flush(); err != nil {
				t.Errorf("flush partial reply: %v", err)
			}
			<-r.Context().Done()
			return
		}
		_, _ = rw.Write(make([]byte, integrationLightSize))
	default:
		http.NotFound(rw, r)
	}
}

func (w *integrationWorker) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { w.serve(t, rw, r) })
}

func (w *integrationWorker) restart(t *testing.T) error {
	addr := w.server.Listener.Addr().String()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("restart %s on %s: %w", w.name, addr, err)
	}
	server := httptest.NewUnstartedServer(w.handler(t))
	if err := server.Listener.Close(); err != nil {
		listener.Close()
		return err
	}
	server.Listener = listener
	server.Start()
	w.server = server
	return nil
}

type integrationHALB struct {
	*router.HALB
	mu       sync.Mutex
	outcomes map[integrationObservation]int
}

type integrationObservation struct {
	backend string
	class   router.Class
	kind    router.OutcomeKind
}

func (p *integrationHALB) ObserveOutcome(o router.Outcome) {
	p.HALB.ObserveOutcome(o)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outcomes[integrationObservation{o.Backend.Name, o.Class, o.Kind}]++
}

type integrationEvent struct {
	router.PassiveEvent
	Backend string
	Outcome string
	SinceMS *int64 `json:"since_start_ms"`
}

type integrationProxy struct {
	workers  []*integrationWorker
	registry *router.Registry
	server   *httptest.Server
	client   *http.Client
	halb     *integrationHALB
	halbCPU  []float64
	file     string
	started  time.Time
	stop     func()
	nextID   atomic.Uint64
}

func newIntegrationProxy(t *testing.T, policy string, workers []*integrationWorker, passive, awareness bool) *integrationProxy {
	t.Helper()
	// Reuse the existing full proxy config, replacing only the knobs under test.
	data, err := os.ReadFile(writeHALBConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	backends := make([]map[string]string, 0, len(workers))
	for _, w := range workers {
		backends = append(backends, map[string]string{"name": w.name, "url": w.server.URL})
	}
	config["backends"], err = json.Marshal(backends)
	if err != nil {
		t.Fatal(err)
	}
	config["halb"] = fmt.Appendf(nil, `{"reference_latency_ms":{"light":1,"cpu":2,"io":3},"capacity_units":5,"slow_start_ms":%d,"error_awareness":%t}`,
		integrationRamp.Milliseconds(), awareness)
	config["lrt_decay"] = json.RawMessage(`{"idle_ms":10000}`)
	config["transport"] = fmt.Appendf(nil, `{"dial_timeout_ms":1000,"response_header_timeout_ms":%d,"forward_deadline_ms":%d,"idle_conn_timeout_ms":30000,"max_idle_conns_per_host":100}`,
		integrationHeaders.Milliseconds(), integrationDeadline.Milliseconds())
	if passive {
		config["passive_health"] = fmt.Appendf(nil, `{"consecutive_failures":%d,"cooldown_ms":%d,"max_ejected":1}`, integrationThreshold, integrationCooldown.Milliseconds())
	}
	data, err = json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "proxy.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]string{"-config", path, "-policy", policy})
	if err != nil {
		t.Fatal(err)
	}

	p := &integrationProxy{workers: workers, registry: router.NewRegistry(cfg.Backends), started: time.Now()}
	p.file = filepath.Join(filepath.Dir(path), "events.jsonl")
	file, err := os.Create(p.file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	cfg.events = logPassiveEvents(log.New(file, "", 0), p.started)
	if policy == "halb" {
		p.halb = &integrationHALB{HALB: cfg.newPolicy(p.registry).(*router.HALB), outcomes: make(map[integrationObservation]int)}
		cfg.newPolicy = func(*router.Registry) router.Policy { return p.halb }
	}
	checker := health.NewChecker(cfg.Backends, p.registry, nil)
	handler := newProxyHandler(cfg, p.registry, checker, nil)
	p.server = httptest.NewTestServer(t, handler)
	p.client = p.server.Client()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		checker.Run(ctx)
	}()
	p.stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(func() {
		p.stop()
		p.events(t)
	})
	return p
}

func integrationWorkers(t *testing.T, count int) []*integrationWorker {
	t.Helper()
	workers := make([]*integrationWorker, count)
	for i := range workers {
		w := &integrationWorker{name: fmt.Sprintf("worker%d", i+1)}
		w.server = httptest.NewServer(w.handler(t))
		t.Cleanup(w.server.Close)
		workers[i] = w
	}
	return workers
}

func (p *integrationProxy) ready(t *testing.T, names ...string) {
	t.Helper()
	deadline := time.Now().Add(3 * readinessProbeInterval)
	for {
		var ready []string
		for _, backend := range p.registry.Eligible() {
			ready = append(ready, backend.Name)
		}
		if slices.Equal(ready, names) {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("readiness = %v, want %v", ready, names)
		}
		time.Sleep(integrationRamp / 10)
	}
}

type integrationReply struct {
	backend string
	status  int
	length  int
	err     error
}

func (p *integrationProxy) enableHALBScoring(t *testing.T, cpu ...float64) {
	t.Helper()
	if p.halb == nil {
		return
	}
	p.halbCPU = cpu
	t.Cleanup(func() {
		if got := p.halb.Fallbacks(); got != 0 {
			t.Errorf("HALB fell back to Least Requests %d times, want 0", got)
		}
	})
}

func (p *integrationProxy) request(t *testing.T) integrationReply {
	t.Helper()
	// Readiness and recovery waits can advance past HALB's CPU freshness limit.
	now := time.Now()
	for i, cpu := range p.halbCPU {
		p.registry.SetCPU(p.workers[i].name, cpu, now)
	}
	id := strconv.FormatUint(p.nextID.Add(1), 10)
	ctx, cancel := context.WithTimeout(t.Context(), readinessProbeInterval)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/light", nil)
	req.URL.Scheme, req.URL.Host = "http", "example.com"
	req.RequestURI = ""
	req.Close = true // A fresh connection keeps client retries out of the request accounting.
	req.Header.Set("X-Request-ID", id)
	resp, err := p.client.Do(req)
	reply := integrationReply{err: err}
	if resp != nil {
		defer resp.Body.Close()
		reply.status = resp.StatusCode
		buf, err := io.ReadAll(resp.Body)
		reply.length, reply.err = len(buf), err
	}
	for _, worker := range p.workers {
		if _, reached := worker.hits.LoadAndDelete(id); reached {
			if reply.backend != "" {
				t.Errorf("request %s reached both %s and %s", id, reply.backend, worker.name)
			}
			reply.backend = worker.name
		}
	}
	return reply
}

func (p *integrationProxy) clients(t *testing.T, n int) <-chan integrationReply {
	t.Helper()
	start := make(chan struct{})
	results := make(chan integrationReply, n)
	for range n {
		go func() {
			<-start
			results <- p.request(t)
		}()
	}
	close(start)
	return results
}

func (p *integrationProxy) assertHALB(t *testing.T, want map[integrationObservation]int) {
	t.Helper()
	if p.halb == nil {
		return
	}
	p.halb.mu.Lock()
	defer p.halb.mu.Unlock()
	if !maps.Equal(p.halb.outcomes, want) {
		t.Errorf("HALB outcomes = %v, want %v", p.halb.outcomes, want)
	}
	clear(p.halb.outcomes)
}

func (p *integrationProxy) events(t *testing.T) []integrationEvent {
	t.Helper()
	data, err := os.ReadFile(p.file)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		t.Fatalf("event file has an incomplete final line: %q", data)
	}
	var events []integrationEvent
	seen := make(map[uint64]bool)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var event integrationEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("invalid event JSON %q: %v", scanner.Bytes(), err)
		}
		if event.Kind == "" || event.Cause == "" || event.Seq == 0 || seen[event.Seq] ||
			event.Time.IsZero() || event.Time.Location() != time.UTC || event.Time.Before(p.started) ||
			event.SinceMS == nil || *event.SinceMS < 0 ||
			(event.Backend == "" && event.Cause != "none_ready") {
			t.Fatalf("invalid event fields: %s", scanner.Bytes())
		}
		seen[event.Seq] = true
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(events, func(a, b integrationEvent) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	return events
}

func (r integrationReply) check(t *testing.T, backend string, status int, partial bool) {
	t.Helper()
	length := 0
	if status == http.StatusOK {
		length = integrationLightSize
	}
	valid := r.err == nil && r.length == length
	if partial {
		valid = errors.Is(r.err, io.ErrUnexpectedEOF) && r.length == 1
	}
	if r.status != status || r.backend != backend || !valid {
		t.Errorf("reply from %q: status %d, body length %d, error %v; want backend %q, status %d, partial %t",
			r.backend, r.status, r.length, r.err, backend, status, partial)
	}
}
