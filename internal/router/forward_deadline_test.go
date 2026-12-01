package router

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForwardDeadline(t *testing.T) {
	const (
		header    = 180
		forward   = 500
		read      = 850
		write     = 1600
		largeBody = 64 << 20
	)
	waitForCancel := func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}
	t.Run("silent backend header timeout first", func(t *testing.T) {
		t.Parallel()
		f := startForwardDeadlineTest(t, read, write, header, forward, waitForCancel)
		res, err := f.client.Get(f.url)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		f.checkExit(f.startTime(), header, 360, nil)
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", res.StatusCode)
		}
	})
	t.Run("silent backend deadline first after slow upload", func(t *testing.T) {
		t.Parallel()
		first, complete := make(chan struct{}, 1), make(chan time.Time, 1)
		f := startForwardDeadlineTest(t, 1000, 2000, 500, 700, func(_ http.ResponseWriter, r *http.Request) {
			if _, err := io.CopyN(io.Discard, r.Body, 1); err != nil {
				t.Error(err)
				return
			}
			first <- struct{}{}
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
				return
			}
			complete <- time.Now()
			<-r.Context().Done()
		})
		conn := f.dial()
		writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nContent-Length: 2\r\n\r\na")
		start := f.startTime()
		awaitAdversarial(t, f.ctx, first, "first upload byte upstream")
		time.Sleep(time.Until(start.Add(400 * time.Millisecond)))
		writeAdversarial(t, conn, "b")
		finished := awaitAdversarial(t, f.ctx, complete, "complete upload upstream")
		if elapsed := finished.Sub(start); elapsed >= 675*time.Millisecond {
			t.Fatalf("upload took %v, want completion before the deadline", elapsed)
		}
		res := readAdversarialWire(t, bufio.NewReader(conn))
		res.Body.Close()
		f.checkExit(start, 700, 820, nil)
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", res.StatusCode)
		}
	})
	t.Run("mid reply stall aborts connection without latency sample", func(t *testing.T) {
		t.Parallel()
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "2")
			// Streaming replies flush the prefix through the proxy immediately.
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("a"))
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
				return
			}
			<-r.Context().Done()
		})
		res, err := f.client.Get(f.url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || string(body) != "a" || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("reply = %d %q, error = %v, want 200 with truncated body", res.StatusCode, body, err)
		}
		f.checkExit(f.startTime(), forward, 750, http.ErrAbortHandler)
		checkNoLRTSample(t, f.policy)
	})
	t.Run("complete reply records exactly one latency sample", func(t *testing.T) {
		t.Parallel()
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, "ok")
		})
		res, err := f.client.Get(f.url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || string(body) != "ok" || err != nil {
			t.Fatalf("reply = %d %q, error = %v", res.StatusCode, body, err)
		}
		f.checkExit(f.startTime(), 0, header-30, nil)
		checkLRTSample(t, f.policy, f.backend, ClassLight)
		checkNoLRTSample(t, f.policy)
	})
	t.Run("complete reply records latency after forwarding deadline", func(t *testing.T) {
		t.Parallel()
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, "reply")
		}))
		cfg := proxyTestConfig(t, upstream.URL)
		cfg.Transport.ForwardDeadlineMS = 1000
		reg := NewRegistry(cfg.Backends)
		backend := cfg.Backends[0]
		setEligible(t, reg, backend, true)
		policy := &lrtRecordingPolicy{NewLeastResponseTime(reg, cfg.LRTEWMAAlpha), make(chan lrtSample, 4)}
		rec := httptest.NewRecorder()
		w := lrtTestWriter{rec, func(p []byte) (int, error) {
			time.Sleep(1200 * time.Millisecond)
			return rec.Write(p)
		}}
		NewProxy(cfg, reg, policy).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/light", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "reply" {
			t.Fatalf("reply = %d %q, want 200 reply", rec.Code, rec.Body.String())
		}
		checkLRTSample(t, policy, backend, ClassLight)
		checkNoLRTSample(t, policy)
	})
	t.Run("deadline applies to round robin", func(t *testing.T) {
		t.Parallel()
		const deadline = 100
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		}))
		cfg := proxyTestConfig(t, upstream.URL)
		cfg.Transport.ForwardDeadlineMS = deadline
		reg := NewRegistry(cfg.Backends)
		setEligible(t, reg, cfg.Backends[0], true)
		proxy := NewProxy(cfg, reg, new(RoundRobin))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/light", nil)
		start := time.Now()
		serve(t, proxy, req, http.StatusBadGateway, "")
		checkForwardElapsed(t, "proxy handler exit", time.Since(start), deadline, 700)
	})
	t.Run("client cancellation ends forwarding immediately", func(t *testing.T) {
		t.Parallel()
		f := startForwardDeadlineTest(t, read, write, header, forward, waitForCancel)
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			res, err := f.client.Do(req)
			if res != nil {
				res.Body.Close()
			}
			result <- err
		}()
		start := f.startTime()
		f.waitForBackend()
		cancel()
		if err := awaitAdversarial(t, f.ctx, result, "client cancellation"); !errors.Is(err, context.Canceled) {
			t.Fatalf("client error = %v, want cancellation", err)
		}
		f.checkExit(start, 0, header-30, nil)
	})
	for _, tc := range []struct {
		name        string
		read, upper int
		disconnect  bool
	}{
		{"stalled client upload read timeout first", 260, 420, false},
		{"stalled client upload deadline first", read, 1100, false},
		{"stalled client upload client disconnect", read, header - 30, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			received := make(chan struct{}, 1)
			uploadEnded := make(chan time.Time, 1)
			f := startForwardDeadlineTest(t, tc.read, write, header, forward, func(_ http.ResponseWriter, r *http.Request) {
				if _, err := io.CopyN(io.Discard, r.Body, 1); err != nil {
					t.Error(err)
					return
				}
				received <- struct{}{}
				io.Copy(io.Discard, r.Body)
				uploadEnded <- time.Now()
			})
			conn := f.dial()
			writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nContent-Length: 2\r\n\r\na")
			start := f.startTime()
			awaitAdversarial(t, f.ctx, received, "partial client upload upstream")
			if tc.disconnect {
				disconnected := time.Now()
				conn.Close()
				f.checkExit(disconnected, 0, tc.upper, nil)
				return
			}
			f.checkExit(start, tc.read, tc.upper, nil)
			if tc.read > forward {
				ended := awaitAdversarial(t, f.ctx, uploadEnded, "upstream upload cancellation")
				checkForwardElapsed(t, "upstream upload cancellation", ended.Sub(start), forward, 750)
			}
		})
	}
	t.Run("chunked upload is buffered before the deadline starts", func(t *testing.T) {
		t.Parallel()
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if string(body) != "a" || err != nil {
				t.Errorf("upstream body = %q, error = %v, want a", body, err)
			}
			io.WriteString(w, "ok")
		})
		conn := f.dial()
		writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n")
		start := f.startTime()
		time.Sleep(time.Until(start.Add((forward + 50) * time.Millisecond)))
		if got := f.calls.Load(); got != 0 {
			t.Fatalf("upstream contacts during buffering = %d, want 0", got)
		}
		writeAdversarial(t, conn, "0\r\n\r\n")
		res := readAdversarialWire(t, bufio.NewReader(conn))
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || string(body) != "ok" || err != nil {
			t.Fatalf("reply = %d %q, error = %v, want 200 ok", res.StatusCode, body, err)
		}
		f.checkExit(start, forward+50, read, nil)
	})
	for _, tc := range []struct {
		name                  string
		size, expected, upper int
	}{
		{"backend ignores small upload until header timeout", 64, header, 360},
		{"backend ignores large upload until deadline", largeBody, forward, 750},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := startForwardDeadlineTest(t, read, write, header, forward, func(_ http.ResponseWriter, r *http.Request) {
				if r.ContentLength != int64(tc.size) {
					t.Errorf("upstream length = %d, want %d", r.ContentLength, tc.size)
				}
				// The backend deliberately leaves its receive buffer full.
				<-t.Context().Done()
			})
			req, err := http.NewRequest(http.MethodPost, f.url, io.LimitReader(forwardZeroReader{}, int64(tc.size)))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = int64(tc.size)
			res, err := f.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			f.checkExit(f.startTime(), tc.expected, tc.upper, nil)
			if res.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", res.StatusCode)
			}
		})
	}
	t.Run("unread download waits for server write timeout", func(t *testing.T) {
		t.Parallel()
		// Keep the default TCP buffers. On macOS, 4 KiB buffers left the
		// proxy reading upstream at the deadline instead of blocked in Write.
		upstreamCanceled := make(chan time.Time, 1)
		f := startForwardDeadlineTest(t, read, write, header, forward, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(largeBody))
			block := bytes.Repeat([]byte("x"), 32<<10)
			for sent := 0; sent < largeBody; sent += len(block) {
				if _, err := w.Write(block); err != nil {
					<-r.Context().Done()
					upstreamCanceled <- time.Now()
					return
				}
			}
			t.Error("upstream wrote the entire unread response")
		})
		conn := f.dial()
		writeAdversarial(t, conn, "GET /light HTTP/1.1\r\nHost: proxy\r\nConnection: close\r\n\r\n")
		start := f.startTime()
		canceled := awaitAdversarial(t, f.ctx, upstreamCanceled, "upstream cancellation")
		checkForwardElapsed(t, "upstream cancellation", canceled.Sub(start), forward, 750)
		f.checkExit(start, write, 1950, http.ErrAbortHandler)
		failed := awaitAdversarial(t, f.ctx, f.writeErrors, "downstream write failure")
		var netErr net.Error
		if !errors.As(failed.err, &netErr) || !netErr.Timeout() {
			t.Errorf("write error = %v, want network timeout", failed.err)
		}
		if !failed.started.Before(start.Add((forward-25)*time.Millisecond)) || !canceled.Before(failed.ended) {
			t.Errorf("downstream write [%v, %v] after %d bytes did not span deadline; upstream canceled at %v",
				failed.started.Sub(start), failed.ended.Sub(start), failed.bytes, canceled.Sub(start))
		}
	})
}

type forwardExit struct {
	at         time.Time
	panicValue any
	active     int
}

type forwardWriteFailure struct {
	started, ended time.Time
	bytes          int
	err            error
}

type forwardDeadlineTest struct {
	t           *testing.T
	ctx         context.Context
	url         string
	client      *http.Client
	server      *httptest.Server
	backend     *Backend
	policy      *lrtRecordingPolicy
	started     chan time.Time
	exited      chan forwardExit
	contacted   chan struct{}
	calls       atomic.Int64
	writeErrors chan forwardWriteFailure
}

func startForwardDeadlineTest(t *testing.T, read, write, header, forward int, upstreamHandler http.HandlerFunc, options ...ProxyOption) *forwardDeadlineTest {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	f := &forwardDeadlineTest{
		t: t, ctx: ctx, started: make(chan time.Time, 1), exited: make(chan forwardExit, 1),
		contacted: make(chan struct{}), writeErrors: make(chan forwardWriteFailure, 1),
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.calls.Add(1) == 1 {
			close(f.contacted)
		}
		upstreamHandler(w, r)
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(cancel)

	input := strings.NewReplacer(
		`"server":{"read_header_timeout_ms":5000,"read_timeout_ms":10000,"write_timeout_ms":30000`,
		fmt.Sprintf(`"server":{"read_header_timeout_ms":100,"read_timeout_ms":%d,"write_timeout_ms":%d`, read, write),
		`"response_header_timeout_ms":10000`,
		fmt.Sprintf(`"response_header_timeout_ms":%d,"forward_deadline_ms":%d`, header, forward),
		`"max_request_bytes":1048576`, `"max_request_bytes":67108864`,
		"http://worker1:8080", upstream.URL,
	).Replace(routerConfig)
	cfg, err := LoadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	f.backend = cfg.Backends[0]
	reg := NewRegistry(cfg.Backends)
	setEligible(t, reg, f.backend, true)
	f.policy = &lrtRecordingPolicy{NewLeastResponseTime(reg, cfg.LRTEWMAAlpha), make(chan lrtSample, 4)}
	proxy := NewProxy(cfg, reg, f.policy, options...)
	server := httptest.NewUnstartedServer(nil)
	server.Config = NewServer(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.started <- time.Now()
		defer func() {
			p := recover()
			f.exited <- forwardExit{time.Now(), p, reg.Active(f.backend.Name)}
			if p != nil {
				panic(p)
			}
		}()
		var written int
		proxy.ServeHTTP(&adversarialWriter{ResponseWriter: w, write: func(p []byte) (int, error) {
			started := time.Now()
			n, err := w.Write(p)
			written += n
			if err != nil {
				f.writeErrors <- forwardWriteFailure{started, time.Now(), written, err}
			}
			return n, err
		}}, r)
	}))
	server.Start()
	t.Cleanup(server.Close)
	f.server = server
	f.url, f.client = server.URL+"/light", server.Client()
	f.client.Timeout = 5 * time.Second
	return f
}

type forwardZeroReader struct{}

func (forwardZeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func (f *forwardDeadlineTest) dial() *net.TCPConn {
	f.t.Helper()
	return dialAdversarial(f.t, f.ctx, f.server)
}

func (f *forwardDeadlineTest) startTime() time.Time {
	f.t.Helper()
	return awaitAdversarial(f.t, f.ctx, f.started, "proxy handler entry")
}

func (f *forwardDeadlineTest) waitForBackend() {
	f.t.Helper()
	awaitAdversarial(f.t, f.ctx, f.contacted, "request arrival upstream")
}

func (f *forwardDeadlineTest) checkExit(start time.Time, expected, upper int, wantPanic any) {
	f.t.Helper()
	exit := awaitAdversarial(f.t, f.ctx, f.exited, "proxy handler exit")
	checkForwardElapsed(f.t, "proxy handler exit", exit.at.Sub(start), expected, upper)
	if exit.panicValue != wantPanic {
		f.t.Errorf("proxy panic = %v, want %v", exit.panicValue, wantPanic)
	}
	if exit.active != 0 {
		f.t.Errorf("active after handler exit = %d, want 0", exit.active)
	}
	if got := f.calls.Load(); got != 1 {
		f.t.Errorf("upstream contacts = %d, want 1", got)
	}
}

func checkForwardElapsed(t *testing.T, event string, elapsed time.Duration, expected, upper int) {
	t.Helper()
	lower := time.Duration(max(0, expected-25)) * time.Millisecond
	limit := time.Duration(upper) * time.Millisecond
	if elapsed < lower || elapsed >= limit {
		t.Errorf("%s after %v, want [%v, %v)", event, elapsed, lower, limit)
	}
}
