package router

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type outcomeServer struct {
	t       *testing.T
	ctx     context.Context
	server  *httptest.Server
	reg     *Registry
	backend *Backend
	policy  *lrtRecordingPolicy
	exits   chan any
	first   chan Outcome
	second  chan Outcome
	events  chan PassiveEvent
}

func startOutcomeServer(t *testing.T, cfg Config, wrap func(http.Handler) http.Handler) *outcomeServer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	t.Cleanup(cancel)
	f := &outcomeServer{
		t: t, ctx: ctx, reg: NewRegistry(cfg.Backends), backend: cfg.Backends[0],
		exits: make(chan any, 8), first: make(chan Outcome, 8), second: make(chan Outcome, 8),
		events: make(chan PassiveEvent, 8),
	}
	for _, backend := range cfg.Backends {
		setEligible(t, f.reg, backend, true)
	}
	f.policy = &lrtRecordingPolicy{NewLeastResponseTime(f.reg, cfg.LRTEWMAAlpha), make(chan lrtSample, 8)}
	h := NewProxy(cfg, f.reg, f.policy,
		WithOutcomeConsumer(func(outcome Outcome) { f.first <- outcome }),
		WithOutcomeConsumer(func(outcome Outcome) { f.second <- outcome }),
		WithPassiveEvents(func(event PassiveEvent) { f.events <- event }),
	)
	if wrap != nil {
		h = wrap(h)
	}
	f.server = httptest.NewUnstartedServer(nil)
	f.server.Config = NewServer(cfg, observeAdversarialExit(ctx, h, f.exits))
	f.server.Start()
	t.Cleanup(f.server.Close)
	return f
}

func (f *outcomeServer) response() adversarialResponse {
	f.t.Helper()
	res := readAdversarialResponse(f.ctx, f.server)
	return res
}

func (f *outcomeServer) assert(kind OutcomeKind, panicValue any) {
	f.t.Helper()
	checkAdversarialExit(f.t, f.ctx, f.exits, panicValue)
	if kind != OutcomeNone {
		want := Outcome{ClassLight, f.backend, kind}
		first := awaitAdversarial(f.t, f.ctx, f.first, "first outcome")
		second := awaitAdversarial(f.t, f.ctx, f.second, "second outcome")
		if first != want || second != first {
			f.t.Fatalf("outcomes = %+v, %+v, want %+v for both", first, second, want)
		}
	}
	if len(f.first) != 0 || len(f.second) != 0 {
		f.t.Fatalf("unexpected additional outcomes: %d, %d", len(f.first), len(f.second))
	}
	checkActiveWork(f.t, f.reg, f.backend.Name, 0)
}

func TestPassiveOutcomeResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wire   int
		kind   OutcomeKind
		sample bool
		serve  http.HandlerFunc
	}{
		{"success", 200, OutcomeSuccess, true, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "reply")
		}},
		{"no content", 204, OutcomeSuccess, true, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}},
		{"redirect", 302, OutcomeSuccess, true, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusFound)
		}},
		{"client status with latency sample", 404, OutcomeClient, true, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusNotFound)
		}},
		{"server status without latency sample", 503, OutcomeBackendFailure, false, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}},
		{"upstream close before headers", 502, OutcomeBackendFailure, false, func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}},
		{"upstream reset before headers", 502, OutcomeBackendFailure, false, func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
				t.Error(err)
			}
			conn.Close()
		}},
		{"malformed upstream header", 502, OutcomeBackendFailure, false, func(w http.ResponseWriter, _ *http.Request) {
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\ninvalid header\r\n\r\n")
			if err := buf.Flush(); err != nil {
				t.Error(err)
			}
		}},
		{"refused upgrade", 502, OutcomeAmbiguous, false, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", "websocket")
			w.WriteHeader(http.StatusSwitchingProtocols)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				tc.serve(w, r)
			}))
			f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), nil)
			if got := f.response(); got.status != tc.wire || got.err != nil {
				t.Fatalf("reply = %+v, want HTTP %d", got, tc.wire)
			}
			f.assert(tc.kind, nil)
			if got := calls.Load(); got != 1 {
				t.Fatalf("upstream attempts = %d, want 1", got)
			}
			if tc.sample {
				checkLRTSample(t, f.policy, f.backend, ClassLight)
			}
			checkNoLRTSample(t, f.policy)
		})
	}
	t.Run("connect failure", func(t *testing.T) {
		t.Parallel()
		upstream := httptest.NewServer(http.NotFoundHandler())
		upstream.Close()
		f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), nil)
		if got := f.response(); got.status != 502 || got.err != nil {
			t.Fatalf("reply = %+v, want 502", got)
		}
		f.assert(OutcomeBackendFailure, nil)
	})
	t.Run("truncated reply panics but records once", func(t *testing.T) {
		t.Parallel()
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "8")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "prefix")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
		}))
		f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), nil)
		if got := f.response(); got.status != 200 || got.body != "prefix" || !errors.Is(got.err, io.ErrUnexpectedEOF) {
			t.Fatalf("reply = %+v, want prefix with unexpected EOF", got)
		}
		f.assert(OutcomeBackendFailure, http.ErrAbortHandler)
		checkNoLRTSample(t, f.policy)
	})
}

const undeclaredTrailerRequest = "POST /light HTTP/1.1\r\nHost: proxy\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n0\r\n"

func TestPassiveOutcomeRejections(t *testing.T) {
	var calls atomic.Int32
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	cfg.PassiveHealth = &PassiveHealthConfig{1, time.Hour.Milliseconds(), 1}
	cfg.Server.MaxRequestBytes = 4
	f := startOutcomeServer(t, cfg, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery == "invalid-header" {
				r.Header.Set("X-Invalid", "invalid\nvalue")
			}
			next.ServeHTTP(w, r)
		})
	})
	for _, tc := range []struct {
		name, wire string
		status     int
	}{
		{"CONNECT", "CONNECT /light HTTP/1.1\r\nHost: proxy\r\n\r\n", 502},
		{"non-ASCII upgrade", "GET /light HTTP/1.1\r\nHost: proxy\r\nConnection: Upgrade\r\nUpgrade: ü\r\n\r\n", 502},
		{"transport header check", "GET /light?invalid-header HTTP/1.1\r\nHost: proxy\r\n\r\n", 502},
		{"undeclared Content-Length trailer", undeclaredTrailerRequest + "Content-Length: 1\r\n\r\n", 502},
		{"undeclared Transfer-Encoding trailer", undeclaredTrailerRequest + "Transfer-Encoding: chunked\r\n\r\n", 502},
		{"undeclared Trailer trailer", undeclaredTrailerRequest + "Trailer: X-Test\r\n\r\n", 502},
		{"unmapped", "GET /unmapped HTTP/1.1\r\nHost: proxy\r\n\r\n", 404},
		{"chunked read error", "POST /light HTTP/1.1\r\nHost: proxy\r\nTransfer-Encoding: chunked\r\n\r\ninvalid\r\n", 400},
		{"oversized", "POST /light HTTP/1.1\r\nHost: proxy\r\nContent-Length: 5\r\n\r\n12345", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialAdversarial(t, f.ctx, f.server)
			defer conn.Close()
			writeAdversarial(t, conn, tc.wire)
			res := readAdversarialWire(t, bufio.NewReader(conn))
			res.Body.Close()
			if res.StatusCode != tc.status {
				t.Fatalf("reply = %d, want %d", res.StatusCode, tc.status)
			}
			subtest := *f
			subtest.t = t
			subtest.assert(OutcomeNone, nil)
			if calls.Load() != 0 || len(f.events) != 0 {
				t.Fatal("rejected request contacted upstream or changed passive state")
			}
		})
	}
	setEligible(t, f.reg, f.backend, false)
	if got := f.response(); got.status != 503 || got.err != nil {
		t.Fatalf("unready reply = %+v, want 503", got)
	}
	f.assert(OutcomeNone, nil)
	setEligible(t, f.reg, f.backend, true)
	if got := f.response(); got.status != 500 || got.err != nil {
		t.Fatalf("ready reply = %+v, want 500", got)
	}
	f.assert(OutcomeBackendFailure, nil)
	if event := awaitAdversarial(t, f.ctx, f.events, "first ejection"); event.Kind != PassiveEjected {
		t.Fatalf("event = %+v, want ejection on first contacted request", event)
	}
}

func TestPassiveOutcomeUploadReset(t *testing.T) {
	const size = 64 << 20
	for _, tc := range []struct {
		name   string
		length int64
	}{
		{"Content-Length", size},
		{"chunked", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			reset := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(reset)
				var first [1]byte
				if _, err := io.ReadFull(r.Body, first[:]); err != nil || first[0] != 'a' || r.ContentLength != tc.length {
					t.Errorf("upstream prefix = %q, length = %d, error = %v", first, r.ContentLength, err)
					return
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
					t.Error(err)
				}
			}))

			// Keep the remainder unsent until the peer has reset the socket.
			tail := io.LimitReader(readerFunc(func(p []byte) (int, error) {
				select {
				case <-reset:
					clear(p)
					return len(p), nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}), size-1)
			deadline, _ := ctx.Deadline()
			o := &forwardingObservation{client: t.Context(), forward: ctx, deadline: deadline, upload: true}
			req, err := http.NewRequestWithContext(context.WithValue(ctx, observationKey{}, o),
				http.MethodPost, upstream.URL, io.MultiReader(strings.NewReader("a"), tail))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = tc.length
			transport := newTransport(proxyTestConfig(t, upstream.URL).Transport)
			t.Cleanup(transport.CloseIdleConnections)
			resp, err := (outcomeTransport{transport}).RoundTrip(req)
			if resp != nil {
				resp.Body.Close()
			}
			if resp != nil || err == nil || ctx.Err() != nil {
				t.Fatalf("RoundTrip = %v, %v, context = %v, want upstream reset before reply", resp, err, ctx.Err())
			}
			if got := o.terminal(true); got != OutcomeAmbiguous {
				t.Fatalf("outcome = %d, want ambiguous after reset: %v", got, err)
			}
		})
	}
}

func TestPassiveOutcomeReadFromUploadFailure(t *testing.T) {
	o := &forwardingObservation{
		client:    t.Context(),
		forward:   t.Context(),
		deadline:  time.Now().Add(time.Hour),
		contact:   true,
		connected: true,
		upload:    true,
	}
	o.recordRoundTrip(nil, &net.OpError{Op: "readfrom", Net: "tcp", Err: syscall.ECONNRESET})
	if got := o.terminal(true); got != OutcomeAmbiguous {
		t.Fatalf("outcome = %d, want ambiguous for a failed upload ReadFrom", got)
	}
}

func TestPassiveOutcomeDeadline(t *testing.T) {
	const (
		header  = 250
		forward = 600
		read    = 1000
		write   = 2000
		large   = 64 << 20
	)
	drain := func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }
	for _, tc := range []struct {
		name       string
		read       int
		disconnect bool
		kind       OutcomeKind
	}{
		{"upload read timeout starts first", 350, false, OutcomeAmbiguous},
		{"deadline expires during client upload read", read, false, OutcomeClient},
		{"client disconnect during upload", read, true, OutcomeClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outcomes := make(chan Outcome, 2)
			firstByte := make(chan struct{})
			f := startForwardDeadlineTest(t, tc.read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.CopyN(io.Discard, r.Body, 1); err == nil {
					close(firstByte)
				}
				drain(w, r)
			}, WithOutcomeConsumer(func(outcome Outcome) { outcomes <- outcome }))
			conn := f.dial()
			writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nContent-Length: 2\r\n\r\na")
			awaitAdversarial(t, f.ctx, firstByte, "first upload byte")
			if tc.disconnect {
				conn.Close()
			}
			checkDeadlineOutcome(t, f, outcomes, tc.kind, nil)
		})
	}
	for _, tc := range []struct {
		name string
		size int64
		kind OutcomeKind
	}{
		{"ignored small upload reaches response-header timeout", 64, OutcomeBackendFailure},
		{"unfinished upstream upload reaches deadline", large, OutcomeAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outcomes := make(chan Outcome, 2)
			f := startForwardDeadlineTest(t, read, write, header, forward, func(_ http.ResponseWriter, r *http.Request) {
				if r.ContentLength != tc.size {
					t.Errorf("upstream body size = %d, want %d", r.ContentLength, tc.size)
				}
				<-t.Context().Done() // Don't read the request body.
			}, WithOutcomeConsumer(func(outcome Outcome) { outcomes <- outcome }))
			req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, f.url, io.LimitReader(forwardZeroReader{}, tc.size))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = tc.size
			res, err := f.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusBadGateway {
				t.Fatalf("reply = %d, want 502", res.StatusCode)
			}
			checkDeadlineOutcome(t, f, outcomes, tc.kind, nil)
		})
	}
	t.Run("sent upload reaches deadline before response headers", func(t *testing.T) {
		t.Parallel()
		outcomes := make(chan Outcome, 2)
		firstByte := make(chan struct{})
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.CopyN(io.Discard, r.Body, 1); err != nil {
				t.Error(err)
				return
			}
			close(firstByte)
			drain(w, r)
			<-r.Context().Done()
		}, WithOutcomeConsumer(func(outcome Outcome) { outcomes <- outcome }))
		conn := f.dial()
		writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nContent-Length: 2\r\n\r\na")
		start := f.startTime()
		awaitAdversarial(t, f.ctx, firstByte, "first upload byte")
		time.Sleep(time.Until(start.Add(475 * time.Millisecond)))
		writeAdversarial(t, conn, "b")
		res := readAdversarialWire(t, bufio.NewReader(conn))
		res.Body.Close()
		if res.StatusCode != 502 {
			t.Fatalf("reply = %d, want 502", res.StatusCode)
		}
		checkDeadlineOutcome(t, f, outcomes, OutcomeAmbiguous, nil)
	})
	t.Run("expiry during upstream body read", func(t *testing.T) {
		t.Parallel()
		outcomes := make(chan Outcome, 2)
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "2")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "a")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			<-r.Context().Done()
		}, WithOutcomeConsumer(func(outcome Outcome) { outcomes <- outcome }))
		res, err := f.client.Get(f.url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if _, err := io.ReadAll(res.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("reply body = %v, want unexpected EOF", err)
		}
		checkDeadlineOutcome(t, f, outcomes, OutcomeBackendFailure, http.ErrAbortHandler)
	})
	t.Run("expiry during slow client download", func(t *testing.T) {
		t.Parallel()
		outcomes := make(chan Outcome, 2)
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(large))
			_, _ = io.CopyN(w, forwardZeroReader{}, large)
		}, WithOutcomeConsumer(func(outcome Outcome) { outcomes <- outcome }))
		conn := f.dial()
		writeAdversarial(t, conn, "GET /light HTTP/1.1\r\nHost: proxy\r\nConnection: close\r\n\r\n")
		checkDeadlineOutcome(t, f, outcomes, OutcomeClient, http.ErrAbortHandler)
		err := awaitAdversarial(t, f.ctx, f.writeErrors, "server write timeout").err
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Errorf("downstream error = %v, want a timeout", err)
		}
	})
}

func checkDeadlineOutcome(t *testing.T, f *forwardDeadlineTest, outcomes <-chan Outcome, kind OutcomeKind, panicValue any) {
	t.Helper()
	exit := awaitAdversarial(t, f.ctx, f.exited, "proxy exit")
	if exit.panicValue != panicValue || exit.active != 0 || f.calls.Load() != 1 {
		t.Errorf("exit = %+v, attempts = %d, want panic %v, no active work, one attempt", exit, f.calls.Load(), panicValue)
	}
	want := Outcome{ClassLight, f.backend, kind}
	if got := awaitAdversarial(t, f.ctx, outcomes, "outcome"); got != want || len(outcomes) != 0 {
		t.Fatalf("outcome = %+v, extra = %d, want one %+v", got, len(outcomes), want)
	}
	checkNoLRTSample(t, f.policy)
}

func TestPassiveOutcomeDeadlinePhases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		unread int64
		during []operation
		after  []operation
		want   OutcomeKind
	}{
		{"no activity after response headers", 200, 0, nil, nil, OutcomeAmbiguous},
		{"response read starts after expiry", 200, 0, nil, []operation{upstreamRead}, OutcomeAmbiguous},
		{"client read starts after expiry", 0, 1, nil, []operation{clientRead}, OutcomeAmbiguous},
		{"reply read with unfinished upload but no client read", 200, 1, []operation{upstreamRead}, nil, OutcomeBackendFailure},
		{"simultaneous client and upstream read", 200, 1, []operation{upstreamRead, clientRead}, nil, OutcomeClient},
		{"downstream write", 200, 0, []operation{downstreamWrite}, nil, OutcomeClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deadline := time.Now().Add(time.Second)
				// Leave the forwarding context live at the boundary to model
				// the timer callback losing the race with the I/O operation.
				o := &forwardingObservation{client: t.Context(), forward: t.Context(), contact: true,
					deadline: deadline, status: tc.status, unread: tc.unread}
				for _, op := range tc.during {
					o.begin(op)
				}
				time.Sleep(time.Until(deadline))
				for _, op := range tc.after {
					o.begin(op)
				}
				for _, op := range tc.during {
					o.end(op, 0, context.DeadlineExceeded)
				}
				for _, op := range tc.after {
					o.end(op, 0, context.DeadlineExceeded)
				}
				if got := o.terminal(true); got != tc.want {
					t.Fatalf("outcome = %d, want %d", got, tc.want)
				}
			})
		})
	}
}

func TestPassiveOutcomeCancelObservedAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, cancel := context.WithCancel(t.Context())
		defer cancel()
		deadline := time.Now().Add(time.Second)
		forward, stop := context.WithDeadline(client, deadline)
		defer stop()
		o := &forwardingObservation{client: client, forward: forward, deadline: deadline, contact: true, status: 200}
		o.begin(upstreamRead)
		cancel()
		time.Sleep(time.Until(deadline) + time.Nanosecond)
		o.end(upstreamRead, 0, io.ErrUnexpectedEOF)
		if got := o.terminal(false); got != OutcomeClient {
			t.Fatalf("outcome = %d, want client cancel before deadline", got)
		}
	})
}

func TestPassiveOutcomePrecedence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		readBody bool
	}{
		{"5xx first", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}, false},
		{"RoundTrip failure first", func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}, false},
		{"response-body failure first", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "partial")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := startActiveWorkServer(t, tc.handler)
			cfg := proxyTestConfig(t, upstream.URL)
			transport := newTransport(cfg.Transport)
			t.Cleanup(transport.CloseIdleConnections)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deadline := time.Now().Add(activeWorkTimeout)
			forward, stop := context.WithDeadline(ctx, deadline)
			defer stop()
			o := &forwardingObservation{client: ctx, forward: forward, deadline: deadline}
			req, err := http.NewRequestWithContext(context.WithValue(forward, observationKey{}, o), http.MethodGet, upstream.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := (outcomeTransport{transport}).RoundTrip(req)
			if res != nil {
				defer res.Body.Close()
			}
			if tc.readBody {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadAll(res.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("body error = %v, want unexpected EOF", err)
				}
			}
			cancel()
			o.begin(clientRead)
			o.end(clientRead, 0, io.ErrUnexpectedEOF)
			o.begin(downstreamWrite)
			o.end(downstreamWrite, 0, io.ErrClosedPipe)
			if got := o.terminal(true); got != OutcomeBackendFailure {
				t.Fatalf("outcome after later client errors = %d, want backend failure", got)
			}
		})
	}
	t.Run("5xx persists through expiry during client write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			deadline := time.Now().Add(time.Second)
			o := &forwardingObservation{client: t.Context(), forward: t.Context(), contact: true, deadline: deadline}
			o.recordRoundTrip(&http.Response{StatusCode: 500}, nil)
			o.begin(downstreamWrite)
			time.Sleep(time.Until(deadline))
			o.end(downstreamWrite, 0, context.DeadlineExceeded)
			if got := o.terminal(false); got != OutcomeBackendFailure {
				t.Fatalf("outcome = %d, want backend failure", got)
			}
		})
	})
}

func TestPassiveOutcomeCancellation(t *testing.T) {
	for _, afterHeaders := range []bool{false, true} {
		t.Run(fmt.Sprintf("after headers %v", afterHeaders), func(t *testing.T) {
			reached := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if afterHeaders {
					w.Header().Set("Content-Length", "2")
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "a")
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
				}
				close(reached)
				<-r.Context().Done()
			}))
			f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), nil)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+"/light", nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			if afterHeaders {
				res, err := f.server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				prefix := make([]byte, 1)
				if _, err := io.ReadFull(res.Body, prefix); err != nil || string(prefix) != "a" {
					t.Fatalf("prefix = %q, error = %v", prefix, err)
				}
				cancel()
				f.assert(OutcomeClient, http.ErrAbortHandler)
			} else {
				go func() {
					res, err := f.server.Client().Do(req)
					if res != nil {
						res.Body.Close()
					}
					done <- err
				}()
				awaitAdversarial(t, f.ctx, reached, "upstream arrival")
				cancel()
				if err := awaitAdversarial(t, f.ctx, done, "client return"); !errors.Is(err, context.Canceled) {
					t.Errorf("client error = %v, want cancellation", err)
				}
				f.assert(OutcomeClient, nil)
			}
			checkNoLRTSample(t, f.policy)
		})
	}
}

func TestPassiveOutcomeNeutralLog(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	requestCancel := make(chan context.CancelFunc, 1)
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		(<-requestCancel)()
		<-r.Context().Done()
	}))
	f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			requestCancel <- cancel
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	if got := f.response(); got.status != 502 || got.err != nil {
		t.Fatalf("reply = %+v, want 502", got)
	}
	f.assert(OutcomeClient, nil)
	if got := output.String(); strings.Contains(got, "backend ") || !strings.Contains(got, "proxy forwarding") {
		t.Fatalf("log = %q, want a neutral forwarding error", got)
	}
}

func TestPassiveOutcomeAmbiguousLog(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	f := startOutcomeServer(t, proxyTestConfig(t, upstream.URL), nil)
	if got := f.response(); got.status != http.StatusBadGateway || got.err != nil {
		t.Fatalf("reply = %+v, want 502", got)
	}
	f.assert(OutcomeAmbiguous, nil)
	if got := output.String(); strings.Contains(got, "backend ") || !strings.Contains(got, "proxy forwarding") {
		t.Fatalf("log = %q, want a neutral forwarding error", got)
	}
}

func TestPassiveOutcomeNoRetry(t *testing.T) {
	var calls atomic.Int32
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusNoContent)
		case 2:
			panic(http.ErrAbortHandler)
		default:
			t.Error("forwarded request was retried")
		}
	}))
	other := startActiveWorkServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("forwarded request was retried on another backend")
	}))
	cfg := proxyTestConfig(t, upstream.URL, other.URL)
	cfg.PassiveHealth = &PassiveHealthConfig{1, time.Hour.Milliseconds(), 1}
	f := startOutcomeServer(t, cfg, nil)
	setEligible(t, f.reg, cfg.Backends[1], false)
	if got := f.response(); got.status != 204 || got.err != nil {
		t.Fatalf("warm-up reply = %+v, want 204", got)
	}
	f.assert(OutcomeSuccess, nil)
	f.policy.Observe(ClassLight, cfg.Backends[1], time.Hour)
	setEligible(t, f.reg, cfg.Backends[1], true)
	if got := f.response(); got.status != 502 || got.err != nil {
		t.Fatalf("failed reply = %+v, want 502", got)
	}
	f.assert(OutcomeBackendFailure, nil)
	if calls.Load() != 2 {
		t.Fatalf("upstream attempts = %d, want two including warm-up", calls.Load())
	}
}

func TestPassiveOutcomeEarlyReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		large bool
		kind  OutcomeKind
	}{
		{"upstream read during unfinished send", 200, true, OutcomeBackendFailure},
		{"also reading the client's body", 200, false, OutcomeClient},
		{"5xx established before expiry", 500, false, OutcomeBackendFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
					t.Error(err)
					return
				}
				if !tc.large {
					if _, err := io.CopyN(io.Discard, r.Body, 1); err != nil {
						t.Error(err)
						return
					}
				}
				w.Header().Set("Content-Length", "2")
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, "a")
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				select {
				case <-r.Context().Done():
				case <-t.Context().Done():
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			cfg.Server.MaxRequestBytes = 64 << 20
			cfg.Server.ReadTimeoutMS = 1200
			cfg.Server.WriteTimeoutMS = 2400
			cfg.Transport.ResponseHeaderTimeoutMS = 300
			cfg.Transport.ForwardDeadlineMS = 650
			f := startOutcomeServer(t, cfg, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
						t.Error(err)
						return
					}
					next.ServeHTTP(w, r)
				})
			})

			var res *http.Response
			if tc.large {
				req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, f.server.URL+"/light",
					io.LimitReader(forwardZeroReader{}, cfg.Server.MaxRequestBytes))
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = cfg.Server.MaxRequestBytes
				res, err = f.server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				conn := dialAdversarial(t, f.ctx, f.server)
				defer conn.Close()
				writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nContent-Length: 2\r\n\r\na")
				res = readAdversarialWire(t, bufio.NewReader(conn))
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if res.StatusCode != tc.code || string(body) != "a" ||
				(!errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET)) {
				t.Fatalf("reply = %d %q, %v, want %d prefix and aborted connection", res.StatusCode, body, err, tc.code)
			}
			f.assert(tc.kind, http.ErrAbortHandler)
			checkNoLRTSample(t, f.policy)
		})
	}
}

func TestPassiveOutcomeFailOpenLatency(t *testing.T) {
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "prime" {
			w.WriteHeader(500)
		} else {
			w.WriteHeader(204)
		}
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	cfg.PassiveHealth = &PassiveHealthConfig{1, time.Hour.Milliseconds(), 1}
	f := startOutcomeServer(t, cfg, nil)
	primePassiveProbe(t, f, 0) // Cooldown is still running.
	if got := f.response(); got.status != 204 || got.err != nil {
		t.Fatalf("fail-open reply = %+v, want 204", got)
	}
	f.assert(OutcomeSuccess, nil)
	if event := awaitAdversarial(t, f.ctx, f.events, "fail-open start"); event.Kind != PassiveFailOpenStart {
		t.Fatalf("event = %+v, want fail_open_start", event)
	}
	want := PassiveEvent{Kind: PassiveIgnored, Outcome: Outcome{ClassLight, f.backend, OutcomeSuccess}}
	if event := awaitAdversarial(t, f.ctx, f.events, "fail-open outcome"); event.Kind != want.Kind || event.Outcome != want.Outcome || len(f.events) != 0 {
		t.Fatalf("event = %+v, want one %+v", event, want)
	}
	checkLRTSample(t, f.policy, f.backend, ClassLight)
	checkNoLRTSample(t, f.policy)
}

func TestPassiveOutcomeWriteErrorBeforeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Second)
		o := &forwardingObservation{client: t.Context(), forward: t.Context(), contact: true, deadline: deadline, status: 200}
		o.begin(downstreamWrite)
		o.end(downstreamWrite, 0, io.ErrClosedPipe)
		time.Sleep(time.Until(deadline))
		if got := o.terminal(false); got != OutcomeClient {
			t.Fatalf("outcome = %d, want client write failure", got)
		}
	})
}
