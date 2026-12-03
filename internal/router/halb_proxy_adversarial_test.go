package router

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHALBAdversarialProxyRelease(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		ready              bool
		status             int
		kind               OutcomeKind
		abort              bool
	}{
		{"success", http.MethodGet, "/cpu", true, http.StatusOK, OutcomeSuccess, false},
		{"500", http.MethodGet, "/cpu", true, http.StatusInternalServerError, OutcomeBackendFailure, false},
		{"dial failure", http.MethodGet, "/cpu", true, http.StatusBadGateway, OutcomeBackendFailure, false},
		{"response-header timeout", http.MethodGet, "/cpu", true, http.StatusBadGateway, OutcomeBackendFailure, false},
		{"forwarding deadline before headers", http.MethodPost, "/cpu", true, http.StatusBadGateway, OutcomeAmbiguous, false},
		{"forwarding deadline after headers", http.MethodGet, "/cpu", true, http.StatusOK, OutcomeBackendFailure, true},
		{"client cancel", http.MethodGet, "/cpu", true, http.StatusBadGateway, OutcomeClient, false},
		{"aborted reply", http.MethodGet, "/cpu", true, http.StatusOK, OutcomeClient, true},
		{"client response", http.MethodGet, "/cpu", true, http.StatusNotFound, OutcomeClient, false},
		{"oversized request", http.MethodPost, "/cpu", true, http.StatusRequestEntityTooLarge, OutcomeNone, false},
		{"no eligible", http.MethodGet, "/cpu", false, http.StatusServiceUnavailable, OutcomeNone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.name {
				case "client cancel":
					cancel()
					<-r.Context().Done()
				case "forwarding deadline before headers":
					if n, err := io.Copy(io.Discard, r.Body); n != 1 || err != nil {
						t.Errorf("upstream upload = %d bytes, %v, want 1 byte", n, err)
					}
					<-r.Context().Done()
				case "response-header timeout":
					<-r.Context().Done()
				case "forwarding deadline after headers":
					w.Header().Set("Content-Length", "2")
					io.WriteString(w, "a")
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
					<-r.Context().Done()
				case "500", "client response":
					w.WriteHeader(tc.status)
				default:
					io.WriteString(w, "reply")
				}
			}))
			if tc.name == "dial failure" {
				upstream.Close()
			}
			cfg := proxyTestConfig(t, upstream.URL)
			half := testHALBConfig
			half.CostUnits.CPU = 11
			cfg.HALB = &half
			cfg.PassiveHealth = &PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: activeWorkTimeout.Milliseconds(), MaxEjected: 1}
			cfg.Server.MaxRequestBytes = 4
			cfg.Transport.ForwardDeadlineMS = 2000
			cfg.Transport.ResponseHeaderTimeoutMS = 1500
			switch tc.name {
			case "response-header timeout":
				cfg.Transport.ResponseHeaderTimeoutMS = 100
			case "forwarding deadline before headers":
				cfg.Transport.ResponseHeaderTimeoutMS = 500
				cfg.Transport.ForwardDeadlineMS = 650
			case "forwarding deadline after headers":
				cfg.Transport.ResponseHeaderTimeoutMS = 400
				cfg.Transport.ForwardDeadlineMS = 500
			}

			reg := NewRegistry(cfg.Backends)
			backend := cfg.Backends[0]
			setEligible(t, reg, backend, tc.ready)
			p := NewHALB(reg, 42, half)
			p.ObserveOutcome(Outcome{Backend: backend, Kind: OutcomeBackendFailure})
			var outcomes []Outcome
			h := NewProxy(cfg, reg, p, WithOutcomeConsumer(func(o Outcome) {
				outcomes = append(outcomes, o)
				checkActiveWork(t, reg, backend.Name, 0)
				checkHALBValue(t, "units at outcome delivery", reg.ActiveUnits(backend.Name), 0)
			}))

			var dials atomic.Int32
			firstDial := make(chan struct{})
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(string) {
				if count := reg.Active(backend.Name); count != 1 {
					t.Errorf("forwarding request count = %d, want 1", count)
				}
				checkHALBValue(t, "forwarding units", reg.ActiveUnits(backend.Name), 11)
				if dials.Add(1) == 1 {
					close(firstDial)
				}
			}})
			var body io.Reader
			switch tc.name {
			case "oversized request":
				body = strings.NewReader("excess")
			case "forwarding deadline before headers":
				upload, send := io.Pipe()
				defer upload.Close()
				defer send.Close()
				body = upload
				go func() {
					select {
					case <-firstDial:
					case <-ctx.Done():
						return
					}
					// The response-header timer starts only after the upload.
					time.Sleep(350 * time.Millisecond)
					io.WriteString(send, "a")
					send.Close()
				}()
			}
			req := httptest.NewRequestWithContext(context.WithValue(ctx, http.ServerContextKey, &http.Server{}), tc.method, tc.path, body)
			if tc.name == "forwarding deadline before headers" {
				req.ContentLength = 1
			}
			rec := httptest.NewRecorder()
			var writer http.ResponseWriter = rec
			if tc.name == "aborted reply" {
				writer = &adversarialWriter{ResponseWriter: rec, write: func([]byte) (int, error) { return 0, io.ErrClosedPipe }}
			}
			panicValue := func() (value any) {
				defer func() { value = recover() }()
				h.ServeHTTP(writer, req)
				return nil
			}()
			var wantPanic any
			if tc.abort {
				wantPanic = http.ErrAbortHandler
			}
			if rec.Code != tc.status || panicValue != wantPanic {
				t.Errorf("status = %d, panic = %v, want %d, %v", rec.Code, panicValue, tc.status, wantPanic)
			}
			var wantOutcomes []Outcome
			if tc.kind != OutcomeNone {
				wantOutcomes = []Outcome{{Class: ClassCPU, Backend: backend, Kind: tc.kind}}
			}
			if attempts := int(dials.Load()); !slices.Equal(outcomes, wantOutcomes) || attempts != len(wantOutcomes) {
				t.Errorf("outcomes = %+v, upstream attempts = %d, want %+v", outcomes, attempts, wantOutcomes)
			}
			wantError := 1.0
			if tc.kind == OutcomeSuccess {
				wantError = .8
			}
			checkHALBEstimate(t, p, backend, wantError, true)
			checkActiveWork(t, reg, backend.Name, 0)
			checkHALBValue(t, "released units", reg.ActiveUnits(backend.Name), 0)
		})
	}
}

func TestHALBAdversarialConcurrentProxyDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	const concurrent = 32
	entered, complete := make(chan struct{}, concurrent), make(chan struct{})
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-complete:
		case <-r.Context().Done():
		}
		if r.URL.RawQuery == "failure" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	half := testHALBConfig
	half.CostUnits.CPU = math.MaxInt
	cfg.HALB = &half
	reg := NewRegistry(cfg.Backends)
	backend := cfg.Backends[0]
	setEligible(t, reg, backend, true)
	h := NewProxy(cfg, reg, NewHALB(reg, 42, half))
	done := make(chan struct{}, concurrent)
	for i := range concurrent {
		go func() {
			path, want := "/cpu", http.StatusOK
			if i%2 != 0 {
				path, want = "/cpu?failure", http.StatusInternalServerError
			}
			serve(t, h, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil), want, "")
			done <- struct{}{}
		}()
	}
	for range concurrent {
		awaitActiveWorkSignal(t, ctx, entered, "concurrent upstream request")
	}
	checkActiveWork(t, reg, backend.Name, concurrent)
	checkHALBValue(t, "overlapping proxy units", reg.ActiveUnits(backend.Name), concurrent*float64(math.MaxInt))
	close(complete)
	for range concurrent {
		awaitActiveWorkSignal(t, ctx, done, "completed concurrent request")
		if count, units := reg.Active(backend.Name), reg.ActiveUnits(backend.Name); count < 0 || units < 0 {
			t.Errorf("negative work during drain: requests = %d, units = %g", count, units)
		}
	}
	checkActiveWork(t, reg, backend.Name, 0)
	checkHALBValue(t, "released concurrent proxy units", reg.ActiveUnits(backend.Name), 0)
}

func TestHALBAdversarialPassiveGenerations(t *testing.T) {
	for _, aware := range []bool{true, false} {
		t.Run(fmt.Sprintf("awareness=%t", aware), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			staleIn, staleOut := make(chan struct{}), make(chan struct{})
			probeIn, probeOut := make(chan struct{}), make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("case") {
				case "stale":
					close(staleIn)
					select {
					case <-staleOut:
					case <-r.Context().Done():
					}
					w.WriteHeader(http.StatusInternalServerError)
				case "eject":
					w.WriteHeader(http.StatusInternalServerError)
				case "probe":
					close(probeIn)
					select {
					case <-probeOut:
					case <-r.Context().Done():
					}
					io.WriteString(w, "probe")
				default:
					io.WriteString(w, "fail-open")
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			half := testHALBConfig
			half.ErrorAwareness = aware
			cfg.HALB = &half
			cfg.PassiveHealth = &PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: 1, MaxEjected: 1}
			reg := NewRegistry(cfg.Backends)
			backend := cfg.Backends[0]
			setEligible(t, reg, backend, true)
			p := NewHALB(reg, 42, half)
			events := make(chan PassiveEvent, 9)
			h := NewProxy(cfg, reg, p, WithPassiveEvents(func(e PassiveEvent) { events <- e }))
			request := func(path string) *http.Request {
				return httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			}
			async := func(path string) <-chan int {
				done := make(chan int, 1)
				go func() {
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, request(path))
					done <- rec.Code
				}()
				return done
			}
			work := func(count int, units float64) {
				t.Helper()
				checkActiveWork(t, reg, backend.Name, count)
				checkHALBValue(t, "active cost across generations", reg.ActiveUnits(backend.Name), units)
			}

			stale := async("/io?case=stale")
			awaitActiveWorkSignal(t, ctx, staleIn, "old-generation request")
			work(1, 2)
			serve(t, h, request("/light?case=eject"), http.StatusInternalServerError, "")
			checkHALBEstimate(t, p, backend, 1, true)
			work(1, 2)
			time.Sleep(time.Duration(cfg.PassiveHealth.CooldownMS) * time.Millisecond)

			probe := async("/cpu?case=probe")
			awaitActiveWorkSignal(t, ctx, probeIn, "recovery probe")
			work(2, 6)
			serve(t, h, request("/light?case=fail-open"), http.StatusOK, "fail-open")
			checkHALBEstimate(t, p, backend, .8, true)
			work(2, 6)
			close(probeOut)
			if got := awaitAdversarial(t, ctx, probe, "completed probe"); got != http.StatusOK {
				t.Fatalf("probe status = %d", got)
			}
			checkHALBEstimate(t, p, backend, .64, true)
			work(1, 2)

			close(staleOut)
			if got := awaitAdversarial(t, ctx, stale, "completed stale request"); got != http.StatusInternalServerError {
				t.Fatalf("stale status = %d", got)
			}
			checkHALBEstimate(t, p, backend, .712, true)
			work(0, 0)
			for _, want := range []PassiveEvent{
				{Kind: PassiveEjected, Outcome: Outcome{ClassLight, backend, OutcomeBackendFailure}},
				{Kind: PassiveHalfOpen, Outcome: Outcome{Backend: backend}},
				{Kind: PassiveProbeStarted, Outcome: Outcome{ClassCPU, backend, OutcomeNone}},
				{Kind: PassiveFailOpenStart, Outcome: Outcome{Backend: backend}},
				{Kind: PassiveIgnored, Outcome: Outcome{ClassLight, backend, OutcomeSuccess}},
				{Kind: PassiveProbeResult, Outcome: Outcome{ClassCPU, backend, OutcomeSuccess}},
				{Kind: PassiveClosed, Outcome: Outcome{ClassCPU, backend, OutcomeSuccess}},
				{Kind: PassiveIgnored, Outcome: Outcome{ClassIO, backend, OutcomeBackendFailure}},
			} {
				if got := awaitAdversarial(t, ctx, events, string(want.Kind)); got.Kind != want.Kind || got.Outcome != want.Outcome {
					t.Errorf("passive event = %+v, want %+v", got, want)
				}
			}
			if len(events) != 0 || !slices.Equal(reg.Eligible(), cfg.Backends) {
				t.Errorf("extra passive events = %d, readiness = %v", len(events), reg.Eligible())
			}
		})
	}
}

func TestHALBAdversarialLegacyPolicyParity(t *testing.T) {
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RawQuery {
		case "failure":
			w.WriteHeader(http.StatusInternalServerError)
		case "client":
			w.WriteHeader(http.StatusBadRequest)
		default:
			io.WriteString(w, "ok")
		}
	}))
	for _, tc := range []struct {
		name string
		new  func(*Registry) Policy
	}{
		{"rr", func(*Registry) Policy { return new(RoundRobin) }},
		{"wrr", func(*Registry) Policy { return new(SmoothWRR) }},
		{"lr", func(r *Registry) Policy { return NewLeastRequests(r) }},
		{"lrt", func(r *Registry) Policy { return NewLeastResponseTime(r, .2) }},
		{"p2c", func(r *Registry) Policy { return NewPowerOfTwoChoices(r, 42) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, passive := range []bool{false, true} {
				var baseline []string
				for _, configured := range []bool{false, true} {
					cfg := proxyTestConfig(t, upstream.URL, upstream.URL, upstream.URL)
					if passive {
						cfg.PassiveHealth = &PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: activeWorkTimeout.Milliseconds(), MaxEjected: 1}
					}
					if configured {
						cfg.HALB = &testHALBConfig
					}
					reg := NewRegistry(cfg.Backends)
					for i, b := range cfg.Backends {
						b.Weight = i + 1
						setEligible(t, reg, b, true)
					}
					held := cfg.Backends[2].Name
					release := reg.Reserve(held)
					var trace []string
					var assigned *Backend
					var class Class
					var oldLatency float64
					var outcomes int
					var lastOutcome Outcome
					p := tc.new(reg)
					lrt, _ := p.(*LeastResponseTime)
					h := NewProxy(cfg, reg, p,
						WithAssignmentObserver(func(_ *http.Request, a Assignment) {
							assigned, class = a.Backend, a.Class
							if lrt != nil {
								oldLatency = lrt.averages[latencyKey{class, assigned}]
							}
							trace = append(trace, "pick:"+assigned.Name)
						}),
						WithOutcomeConsumer(func(o Outcome) {
							outcomes++
							lastOutcome = o
							trace = append(trace, fmt.Sprintf("outcome:%s:%s:%d", o.Backend.Name, o.Class, o.Kind))
						}),
						WithPassiveEvents(func(e PassiveEvent) {
							trace = append(trace, fmt.Sprintf("passive:%s:%s", e.Kind, e.Outcome.Backend.Name))
						}),
					)
					for i, path := range []string{"/light", "/cpu?failure", "/io?client", "/light", "/light", "/cpu", "/io", "/light"} {
						req := httptest.NewRequest(http.MethodGet, path, nil)
						wantStatus, wantBody, wantKind := http.StatusOK, "ok", OutcomeSuccess
						switch req.URL.RawQuery {
						case "failure":
							wantStatus, wantBody, wantKind = http.StatusInternalServerError, "", OutcomeBackendFailure
						case "client":
							wantStatus, wantBody, wantKind = http.StatusBadRequest, "", OutcomeClient
						}
						ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GetConn: func(string) {
							wantCount := 1
							if assigned.Name == held {
								wantCount++
							}
							if got := reg.Active(assigned.Name); got != wantCount {
								t.Errorf("legacy forwarding request count = %d, want %d", got, wantCount)
							}
							wantUnits := 0.0
							if cfg.HALB != nil {
								wantUnits = float64(testHALBConfig.CostUnits.forClass(class))
							}
							checkHALBValue(t, "legacy policy forwarding units", reg.ActiveUnits(assigned.Name), wantUnits)
						}})
						serve(t, h, req.WithContext(ctx), wantStatus, wantBody)
						if want := (Outcome{Class: class, Backend: assigned, Kind: wantKind}); outcomes != i+1 || lastOutcome != want {
							t.Errorf("outcome %d = %+v, delivered = %d, want %+v", i+1, lastOutcome, outcomes, want)
						}
						if lrt != nil {
							key := latencyKey{class, assigned}
							sampled := lrt.averages[key] != oldLatency
							if sampled != (wantStatus < http.StatusInternalServerError) {
								t.Errorf("LRT sample changed = %t on status %d", sampled, wantStatus)
							}
							if sampled {
								// Supply the same latency to the next pick in both traces.
								lrt.averages[key] = float64(time.Duration(assigned.Weight) * time.Nanosecond)
							}
						}
						for _, b := range cfg.Backends {
							wantCount := 0
							if b.Name == held {
								wantCount = 1
							}
							checkActiveWork(t, reg, b.Name, wantCount)
							checkHALBValue(t, "legacy policy released units", reg.ActiveUnits(b.Name), 0)
						}
					}
					release()
					checkActiveWork(t, reg, held, 0)
					if !slices.Equal(reg.Eligible(), cfg.Backends) {
						t.Errorf("readiness changed with passive=%t, HALB configured=%t", passive, configured)
					}
					if ejected := slices.ContainsFunc(trace, func(event string) bool { return strings.HasPrefix(event, "passive:ejected:") }); ejected != passive {
						t.Errorf("passive enabled = %t, ejected = %t", passive, ejected)
					}
					if !configured {
						baseline = trace
					} else if !slices.Equal(trace, baseline) {
						t.Errorf("HALB block changed legacy trace with passive=%t\nbase: %v\n got: %v", passive, baseline, trace)
					}
				}
			}
		})
	}
}
