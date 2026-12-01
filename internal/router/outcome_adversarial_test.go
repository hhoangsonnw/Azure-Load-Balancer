package router

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

func servePassiveAdversarial(t *testing.T, cfg Config, h http.Handler, exits chan any) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	if exits != nil {
		h = observeAdversarialExit(t.Context(), h, exits)
	}
	server.Config = NewServer(cfg, h)
	server.Start()
	server.Client().Timeout = activeWorkTimeout
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})
	return server
}

type adversarialLatencyPolicy struct {
	*lrtRecordingPolicy
	afterSample func()
}

func (p adversarialLatencyPolicy) Observe(class Class, backend *Backend, latency time.Duration) {
	p.lrtRecordingPolicy.Observe(class, backend, latency)
	p.afterSample()
}

// ADR-11 §13 classifies the expiry even when the completed reply also matches §5.
func TestPassiveOutcomeAdversarialCompletedAtExpiry(t *testing.T) {
	const forward = 500 * time.Millisecond
	for _, probe := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			code  int
			write bool
			kind  OutcomeKind
		}{
			{"final write crosses expiry", http.StatusOK, true, OutcomeClient},
			{"all I/O finishes before expiry", http.StatusTemporaryRedirect, false, OutcomeAmbiguous},
		} {
			t.Run(fmt.Sprintf("%s/probe=%t", tc.name, probe), func(t *testing.T) {
				t.Parallel()
				upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.RawQuery == "prime" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Length", "4")
					w.WriteHeader(tc.code)
					_, _ = io.WriteString(w, "done")
				}))
				cfg := proxyTestConfig(t, upstream.URL)
				cfg.PassiveHealth = &PassiveHealthConfig{1, 1, 1}
				cfg.Transport.ForwardDeadlineMS = forward.Milliseconds()
				cfg.Transport.ResponseHeaderTimeoutMS = 300
				f := &outcomeServer{
					t: t, reg: NewRegistry(cfg.Backends), backend: cfg.Backends[0],
					exits: make(chan any, 8), first: make(chan Outcome, 8), second: make(chan Outcome, 8),
					events: make(chan PassiveEvent, 8),
				}
				ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
				t.Cleanup(cancel)
				f.ctx = ctx
				setEligible(t, f.reg, f.backend, true)
				f.policy = &lrtRecordingPolicy{NewLeastResponseTime(f.reg, cfg.LRTEWMAAlpha), make(chan lrtSample, 8)}
				delay := func() { time.Sleep(forward + 100*time.Millisecond) }
				policy := adversarialLatencyPolicy{f.policy, func() {}}
				if !tc.write {
					policy.afterSample = delay
				}
				h := NewProxy(cfg, f.reg, policy,
					WithOutcomeConsumer(func(o Outcome) { f.first <- o }),
					WithOutcomeConsumer(func(o Outcome) { f.second <- o }),
					WithPassiveEvents(func(e PassiveEvent) { f.events <- e }),
				)
				f.server = servePassiveAdversarial(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.write && r.URL.RawQuery == "" {
						dst := w
						w = &adversarialWriter{ResponseWriter: dst, write: func(data []byte) (int, error) {
							delay()
							return dst.Write(data)
						}}
					}
					h.ServeHTTP(w, r)
				}), f.exits)
				if probe {
					primePassiveProbe(t, f, cfg.PassiveHealth.CooldownMS)
				}
				if got := f.response(); got.status != tc.code || got.body != "done" || got.err != nil {
					t.Fatalf("complete reply = %+v, want %d done", got, tc.code)
				}
				f.assert(tc.kind, nil)
				if probe {
					assertPassiveProbe(t, f, tc.kind)
				}
				latency := checkLRTSample(t, f.policy, f.backend, ClassLight)
				if (latency >= forward) != tc.write {
					t.Errorf("LRT sample = %v against deadline %v, delayed write = %t", latency, forward, tc.write)
				}
				checkNoLRTSample(t, f.policy)
			})
		}
	}
}

type adversarialRoundTrip func(*http.Request) (*http.Response, error)

func (rt adversarialRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func newAdversarialObservation(t *testing.T, deadline time.Time, upload bool) (*forwardingObservation, context.CancelFunc) {
	t.Helper()
	client, cancel := context.WithCancel(t.Context())
	forward, stop := context.WithDeadline(client, deadline)
	t.Cleanup(cancel)
	t.Cleanup(stop)
	o := &forwardingObservation{client: client, forward: forward, deadline: deadline, upload: upload}
	if upload {
		o.unread = 1
	}
	return o, cancel
}

func adversarialObservedRoundTrip(t *testing.T, rt http.RoundTripper, o *forwardingObservation, url string) (*http.Response, error) {
	t.Helper()
	ctx := context.WithValue(o.forward, observationKey{}, o)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return (outcomeTransport{rt}).RoundTrip(req)
}

// Gate the report at the RoundTrip boundary. TCP cannot guarantee that a real
// Transport returns the reply instead of a context error after cancellation.
func TestPassiveOutcomeAdversarialLate500(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind OutcomeKind
	}{
		{"client context already done", OutcomeClient},
		{"forwarding deadline already done", OutcomeAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			received := make(chan struct{})
			respond := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(received)
				select {
				case <-respond:
					w.WriteHeader(http.StatusInternalServerError)
				case <-r.Context().Done():
				}
			}))
			o, cancel := newAdversarialObservation(t, time.Now().Add(500*time.Millisecond), false)
			go func() {
				select {
				case <-received:
					if tc.kind == OutcomeClient {
						cancel()
					}
					<-o.forward.Done()
					close(respond)
				case <-t.Context().Done():
				}
			}()
			rt := adversarialRoundTrip(func(req *http.Request) (*http.Response, error) {
				// Keep the socket live so 500 arrives after the tested context
				// is done, without depending on the Transport's select order.
				ctx, stop := context.WithTimeout(context.WithoutCancel(req.Context()), activeWorkTimeout)
				defer stop()
				return upstream.Client().Transport.RoundTrip(req.WithContext(ctx))
			})
			res, err := adversarialObservedRoundTrip(t, rt, o, upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusInternalServerError {
				t.Fatalf("upstream response = %d, want 500", res.StatusCode)
			}
			if got := o.terminal(true); got != tc.kind {
				t.Fatalf("late 500 class = %v, want %v", got, tc.kind)
			}
		})
	}
}

func TestPassiveOutcomeAdversarialPrecedence(t *testing.T) {
	for _, failure := range []string{"5xx", "round trip", "response read"} {
		for _, clientEvent := range []string{"cancel", "upload error", "write error"} {
			t.Run(failure+" first / "+clientEvent, func(t *testing.T) {
				o, cancel := newAdversarialObservation(t, time.Now().Add(activeWorkTimeout), true)
				o.contact = true
				adversarialFailure(o, failure)
				adversarialClientEvent(o, cancel, clientEvent)
				if got := o.terminal(false); got != OutcomeBackendFailure {
					t.Fatalf("first backend failure lost after %s, outcome = %v", clientEvent, got)
				}
			})
			t.Run(clientEvent+" first / "+failure, func(t *testing.T) {
				o, cancel := newAdversarialObservation(t, time.Now().Add(activeWorkTimeout), true)
				o.contact = true
				adversarialClientEvent(o, cancel, clientEvent)
				adversarialFailure(o, failure)
				// ADR-11 §5 explicitly excludes errors after cancellation.
				// The other inversions characterize attribution while the
				// client context is still live.
				want := OutcomeBackendFailure
				if clientEvent == "cancel" || (clientEvent == "upload error" && failure == "round trip") {
					want = OutcomeClient
				}
				if got := o.terminal(false); got != want {
					t.Fatalf("outcome = %v, want %v", got, want)
				}
			})
		}
	}
}

func adversarialFailure(o *forwardingObservation, failure string) {
	switch failure {
	case "5xx":
		o.recordRoundTrip(&http.Response{StatusCode: http.StatusInternalServerError}, nil)
	case "round trip":
		o.recordRoundTrip(nil, io.ErrUnexpectedEOF)
	case "response read":
		o.recordRoundTrip(&http.Response{StatusCode: http.StatusOK}, nil)
		o.begin(upstreamRead)
		o.end(upstreamRead, 0, io.ErrUnexpectedEOF)
	}
}

func adversarialClientEvent(o *forwardingObservation, cancel context.CancelFunc, event string) {
	switch event {
	case "cancel":
		cancel()
	case "upload error":
		o.begin(clientRead)
		o.end(clientRead, 0, io.ErrUnexpectedEOF)
	case "write error":
		o.begin(downstreamWrite)
		o.end(downstreamWrite, 0, io.ErrClosedPipe)
	}
}

func TestPassiveOutcomeAdversarialCanceledDial(t *testing.T) {
	o, cancel := newAdversarialObservation(t, time.Now().Add(activeWorkTimeout), false)
	dialing := make(chan struct{})
	stopDial := make(chan struct{})
	defer close(stopDial)
	rt := newTransport(TransportConfig{})
	t.Cleanup(rt.CloseIdleConnections)
	rt.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(dialing)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-stopDial:
			return nil, context.Canceled
		}
	}
	go func() {
		select {
		case <-dialing:
			cancel()
		case <-stopDial:
		}
	}()
	_, err := adversarialObservedRoundTrip(t, rt, o, "http://127.0.0.1")
	if !errors.Is(err, context.Canceled) || o.terminal(false) != OutcomeClient {
		t.Fatalf("canceled dial = %v, outcome = %v, want cancellation and client", err, o.terminal(false))
	}
}

func TestPassiveOutcomeAdversarialCancelOnReusedConnection(t *testing.T) {
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "cancel" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	reuse := make(chan bool, 4)
	f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "cancel" {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
				reuse <- info.Reused && info.WasIdle
				cancel()
			}}
			next.ServeHTTP(w, r.WithContext(httptrace.WithClientTrace(ctx, trace)))
		})
	})
	if res := f.response(); res.status != http.StatusNoContent || res.err != nil {
		t.Fatalf("warmup = %+v, want 204", res)
	}
	f.assert(OutcomeSuccess, nil)
	checkLRTSample(t, f.policy, f.backend, ClassLight)

	adversarialRequestStatus(t, f.server, "/light?cancel", http.StatusBadGateway)
	f.assert(OutcomeClient, nil)
	if !awaitAdversarial(t, f.ctx, reuse, "eligible idle connection") || len(reuse) != 0 {
		t.Fatal("cancellation did not occur on exactly one reused idle connection")
	}
	checkNoLRTSample(t, f.policy)
}

func TestPassiveOutcomeAdversarialUploadFraming(t *testing.T) {
	for _, name := range []string{"buffered chunked", "expect read timeout first", "expect forwarding deadline first", "early final reply closes upstream"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const forward = 600 * time.Millisecond
			early := name == "early final reply closes upstream"
			chunked := name == "buffered chunked"
			gotBody := make(chan string, 1)
			var contacts atomic.Int32
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				contacts.Add(1)
				if early {
					if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
						t.Error(err)
						return
					}
					first := make([]byte, 1)
					if _, err := io.ReadFull(r.Body, first); err != nil {
						t.Error(err)
						return
					}
					gotBody <- string(first)
					w.Header().Set("Connection", "close")
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Content-Length", "1")
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					_, _ = io.WriteString(w, "x")
					return
				}
				body, _ := io.ReadAll(r.Body)
				gotBody <- string(body)
				w.WriteHeader(http.StatusNoContent)
			}))

			cfg := proxyTestConfig(t, upstream.URL)
			cfg.Transport.ResponseHeaderTimeoutMS = 350
			cfg.Transport.ForwardDeadlineMS = forward.Milliseconds()
			cfg.Server.ReadTimeoutMS = 1400
			if name == "expect read timeout first" {
				cfg.Server.ReadTimeoutMS = 300
			}
			f := startOutcomeServer(t, cfg, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if early {
						if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
							t.Error(err)
							return
						}
					}
					next.ServeHTTP(w, r)
				})
			})
			conn := dialAdversarial(t, f.ctx, f.server)
			defer conn.Close()
			wire := bufio.NewReader(conn)
			headers := "POST /light HTTP/1.1\r\nHost: proxy\r\n"
			status, kind := http.StatusBadGateway, OutcomeClient
			wantBody := "a"
			switch {
			case chunked:
				writeAdversarial(t, conn, headers+"Transfer-Encoding: chunked\r\n\r\n1\r\na\r\n")
				time.Sleep(forward + 100*time.Millisecond)
				if contacts.Load() != 0 {
					t.Fatal("upstream contacted before chunked body was buffered")
				}
				writeAdversarial(t, conn, "1\r\nb\r\n0\r\n\r\n")
				status, kind, wantBody = http.StatusNoContent, OutcomeSuccess, "ab"
			case early:
				writeAdversarial(t, conn, headers+"Content-Length: 2\r\n\r\na")
				status = http.StatusRequestEntityTooLarge
			default:
				writeAdversarial(t, conn, headers+"Content-Length: 2\r\nExpect: 100-continue\r\n\r\n")
				interim := readAdversarialWire(t, wire)
				interim.Body.Close()
				if interim.StatusCode != http.StatusContinue {
					t.Fatalf("before upload = %d, want 100 Continue", interim.StatusCode)
				}
				writeAdversarial(t, conn, "a")
				if name == "expect read timeout first" {
					kind = OutcomeAmbiguous
				}
			}

			var reply *http.Response
			for {
				reply = readAdversarialWire(t, wire)
				if reply.StatusCode >= 200 {
					break
				}
				reply.Body.Close()
			}
			body, err := io.ReadAll(reply.Body)
			reply.Body.Close()
			if reply.StatusCode != status || err != nil || (early && string(body) != "x") {
				t.Fatalf("reply = %d %q, %v, want status %d", reply.StatusCode, body, err, status)
			}
			if early {
				// The client can finish its upload only after it has read the final reply.
				writeAdversarial(t, conn, "b")
			}
			f.assert(kind, nil)
			if got := awaitAdversarial(t, f.ctx, gotBody, "upstream upload"); got != wantBody || contacts.Load() != 1 {
				t.Fatalf("upstream body = %q, contacts = %d, want %q once", got, contacts.Load(), wantBody)
			}
			if early || chunked {
				checkLRTSample(t, f.policy, f.backend, ClassLight)
			}
			checkNoLRTSample(t, f.policy)
		})
	}
}
