package router

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestPassiveProbationRelease(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       OutcomeKind
		panicValue any
	}{
		{"reply", OutcomeSuccess, nil},
		{"client status", OutcomeClient, nil},
		{"rejection", OutcomeNone, nil},
		{"forbidden trailer", OutcomeNone, nil},
		{"cancel", OutcomeClient, nil},
		{"panic", OutcomeAmbiguous, http.ErrAbortHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reached := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.RawQuery {
				case "prime":
					w.WriteHeader(500)
				case "client":
					w.WriteHeader(404)
				case "cancel":
					close(reached)
					<-r.Context().Done()
				default:
					w.WriteHeader(204)
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			cfg.PassiveHealth = &PassiveHealthConfig{1, 1, 1}
			f := startOutcomeServer(t, cfg, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.RawQuery == "panic" {
						w = &adversarialHeaderWriter{ResponseWriter: w, header: func(int) { panic(http.ErrAbortHandler) }}
					}
					next.ServeHTTP(w, r)
				})
			})
			primePassiveProbe(t, f, cfg.PassiveHealth.CooldownMS)

			switch tc.name {
			case "reply":
				if got := f.response(); got.status != 204 || got.err != nil {
					t.Fatalf("probe reply = %+v, want 204", got)
				}
			case "rejection", "forbidden trailer":
				conn := dialAdversarial(t, f.ctx, f.server)
				defer conn.Close()
				wire := "CONNECT /light HTTP/1.1\r\nHost: proxy\r\n\r\n"
				if tc.name == "forbidden trailer" {
					wire = undeclaredTrailerRequest + "Content-Length: 1\r\n\r\n"
				}
				writeAdversarial(t, conn, wire)
				res := readAdversarialWire(t, bufio.NewReader(conn))
				res.Body.Close()
				if res.StatusCode != 502 {
					t.Fatalf("rejected probe status = %d, want 502", res.StatusCode)
				}
			case "panic":
				conn := dialAdversarial(t, f.ctx, f.server)
				defer conn.Close()
				writeAdversarial(t, conn, "GET /light?panic HTTP/1.1\r\nHost: proxy\r\n\r\n")
				if _, err := http.ReadResponse(bufio.NewReader(conn), nil); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("panicking proxy returned %v, want unexpected EOF", err)
				}
			case "cancel":
				ctx, cancel := context.WithCancel(f.ctx)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+"/light?cancel", nil)
				if err != nil {
					t.Fatal(err)
				}
				finished := make(chan error, 1)
				go func() {
					res, err := f.server.Client().Do(req)
					if res != nil {
						res.Body.Close()
					}
					finished <- err
				}()
				awaitAdversarial(t, f.ctx, reached, "probe at upstream")
				checkActiveWork(t, f.reg, f.backend.Name, 1)
				cancel()
				if err := awaitAdversarial(t, f.ctx, finished, "cancelled client"); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled probe returned %v", err)
				}
			default:
				res, err := f.server.Client().Get(f.server.URL + "/light?client")
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				if res.StatusCode != 404 {
					t.Fatalf("client-error reply = %d, want 404", res.StatusCode)
				}
			}

			f.assert(tc.kind, tc.panicValue)
			assertPassiveProbe(t, f, tc.kind)
			if tc.name == "reply" || tc.name == "client status" {
				checkLRTSample(t, f.policy, f.backend, ClassLight)
			}
			checkNoLRTSample(t, f.policy)
			if tc.kind != OutcomeSuccess {
				probeSucceedsAfterRelease(t, f)
			}
		})
	}
}

func TestPassiveProbationTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		read, forward, write int64
		kind                 OutcomeKind
		panicValue           any
	}{
		{"server upload read timeout", 150, 350, 700, OutcomeAmbiguous, nil},
		{"forwarding deadline during upload", 475, 250, 850, OutcomeClient, nil},
		{"forwarding deadline during reply", 150, 250, 650, OutcomeBackendFailure, http.ErrAbortHandler},
		{"server downstream write timeout", 150, 250, 650, OutcomeClient, http.ErrAbortHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reached := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.RawQuery {
				case "prime":
					w.WriteHeader(500)
				case "upload":
					if _, err := io.CopyN(io.Discard, r.Body, 1); err == nil {
						close(reached)
					}
					_, _ = io.Copy(io.Discard, r.Body)
				case "reply":
					w.Header().Set("Content-Length", "2")
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "a")
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
					<-r.Context().Done()
				case "download":
					const size = 64 << 20
					w.Header().Set("Content-Length", strconv.Itoa(size))
					_, _ = io.CopyN(w, forwardZeroReader{}, size)
				default:
					w.WriteHeader(204)
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			cfg.PassiveHealth = &PassiveHealthConfig{1, 1, 1}
			cfg.Transport.ResponseHeaderTimeoutMS = 100
			cfg.Transport.ForwardDeadlineMS = tc.forward
			cfg.Server.ReadTimeoutMS = tc.read
			cfg.Server.WriteTimeoutMS = tc.write
			f := startOutcomeServer(t, cfg, nil)
			primePassiveProbe(t, f, cfg.PassiveHealth.CooldownMS)

			switch tc.name {
			case "forwarding deadline during reply":
				res, err := f.server.Client().Get(f.server.URL + "/light?reply")
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if _, err := io.ReadAll(res.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("response body error = %v, want unexpected EOF", err)
				}
			case "server downstream write timeout":
				conn := dialAdversarial(t, f.ctx, f.server)
				defer conn.Close()
				writeAdversarial(t, conn, "GET /light?download HTTP/1.1\r\nHost: proxy\r\nConnection: close\r\n\r\n")
			default:
				conn := dialAdversarial(t, f.ctx, f.server)
				defer conn.Close()
				writeAdversarial(t, conn, "POST /light?upload HTTP/1.1\r\nHost: proxy\r\nContent-Length: 2\r\n\r\na")
				awaitAdversarial(t, f.ctx, reached, "probe with incomplete upload")
				checkActiveWork(t, f.reg, f.backend.Name, 1)
			}

			f.assert(tc.kind, tc.panicValue)
			assertPassiveProbe(t, f, tc.kind)
			if tc.kind != OutcomeBackendFailure {
				probeSucceedsAfterRelease(t, f)
			}
		})
	}
}

func primePassiveProbe(t *testing.T, f *outcomeServer, cooldownMS int64) {
	t.Helper()
	res, err := f.server.Client().Get(f.server.URL + "/light?prime")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 500 {
		t.Fatalf("priming reply = %d, want 500", res.StatusCode)
	}
	f.assert(OutcomeBackendFailure, nil)
	if event := awaitAdversarial(t, f.ctx, f.events, "ejection"); event.Kind != PassiveEjected {
		t.Fatalf("priming event = %+v, want ejection", event)
	}
	time.Sleep(time.Duration(cooldownMS) * time.Millisecond)
}

func assertPassiveProbe(t *testing.T, f *outcomeServer, kind OutcomeKind) {
	t.Helper()
	want := []PassiveEvent{
		{Kind: PassiveProbeStarted, Outcome: Outcome{ClassLight, f.backend, OutcomeNone}},
		{Kind: PassiveProbeResult, Outcome: Outcome{ClassLight, f.backend, kind}},
	}
	if kind == OutcomeSuccess {
		want = append(want, PassiveEvent{Kind: PassiveClosed, Outcome: want[1].Outcome})
	}
	first := awaitAdversarial(t, f.ctx, f.events, "probe event")
	if first.Kind == PassiveHalfOpen {
		if first.Outcome.Backend != f.backend || first.CooldownEnd == nil {
			t.Fatalf("half-open event = %+v", first)
		}
		first = awaitAdversarial(t, f.ctx, f.events, "probe start")
	}
	if first.Kind != want[0].Kind || first.Outcome != want[0].Outcome {
		t.Fatalf("probe start = %+v, want %+v", first, want[0])
	}
	for _, expected := range want[1:] {
		if event := awaitAdversarial(t, f.ctx, f.events, "probe event"); event.Kind != expected.Kind || event.Outcome != expected.Outcome {
			t.Fatalf("probe event = %+v, want %+v", event, expected)
		}
	}
	if len(f.events) != 0 {
		t.Fatalf("unexpected probe events: %d", len(f.events))
	}
}

func probeSucceedsAfterRelease(t *testing.T, f *outcomeServer) {
	t.Helper()
	if got := f.response(); got.status != 204 || got.err != nil {
		t.Fatalf("next probe reply = %+v, want 204", got)
	}
	f.assert(OutcomeSuccess, nil)
	assertPassiveProbe(t, f, OutcomeSuccess)
	checkLRTSample(t, f.policy, f.backend, ClassLight)
	checkNoLRTSample(t, f.policy)
}
