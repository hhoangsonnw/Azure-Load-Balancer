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
	"testing/synctest"
	"time"
)

func TestForwardDeadline(t *testing.T) {
	const (
		header    = 260
		forward   = 700
		read      = 1000
		write     = 2000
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
		f.checkExit(f.startTime(), header, (header+forward)/2, nil)
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", res.StatusCode)
		}
	})
	t.Run("silent backend deadline first after slow upload", func(t *testing.T) {
		t.Parallel()
		const slowHeader = forward - header/2
		const releaseAfter = forward - slowHeader + header
		first, complete := make(chan struct{}, 1), make(chan time.Time, 1)
		f := startForwardDeadlineTest(t, read, write, slowHeader, forward, func(_ http.ResponseWriter, r *http.Request) {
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
		time.Sleep(time.Until(start.Add(releaseAfter * time.Millisecond)))
		writeAdversarial(t, conn, "b")
		finished := awaitAdversarial(t, f.ctx, complete, "complete upload upstream")
		res := readAdversarialWire(t, bufio.NewReader(conn))
		res.Body.Close()
		// The header timer cannot start before the last byte is released.
		f.checkExit(start, forward, (forward+releaseAfter+slowHeader)/2, nil)
		if elapsed := finished.Sub(start); elapsed >= forward*time.Millisecond {
			t.Fatalf("upload completed after %v, want completion before %v", elapsed, forward*time.Millisecond)
		}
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
		f.checkExit(f.startTime(), forward, (forward+write)/2, http.ErrAbortHandler)
		checkNoLRTSample(t, f.policy)
	})
	for _, tc := range []struct {
		name       string
		writeDelay time.Duration
	}{
		{"complete reply records exactly one latency sample", time.Nanosecond},
		{"complete reply records latency after forwarding deadline", forward*time.Millisecond + time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := new(forwardDeadlineTest)
			upstream := f.startUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
				// Close the upstream connection at EOF so its read loop can finish.
				w.Header().Set("Connection", "close")
				io.WriteString(w, "reply")
			})
			synctest.Test(t, func(t *testing.T) {
				cfg := forwardDeadlineConfig(t, read, write, header, forward, upstream)
				proxy := f.newProxy(t, cfg)
				rec := httptest.NewRecorder()
				w := lrtTestWriter{rec, func(p []byte) (int, error) {
					// The reply is already read. Only the downstream write advances fake time.
					synctest.Sleep(tc.writeDelay)
					return rec.Write(p)
				}}
				start := time.Now()
				proxy.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/light", nil))
				if rec.Code != http.StatusOK || rec.Body.String() != "reply" {
					t.Fatalf("reply = %d %q, want 200 reply", rec.Code, rec.Body.String())
				}
				if tc.writeDelay < forward*time.Millisecond {
					checkForwardElapsed(t, "proxy handler exit", time.Since(start), 0, header/2)
				}
				if got := checkLRTSample(t, f.policy, f.backend, ClassLight); got != tc.writeDelay {
					t.Errorf("sample latency = %v, want %v", got, tc.writeDelay)
				}
				checkNoLRTSample(t, f.policy)
				f.checkIdle(f.registry.Active(f.backend.Name))
			})
		})
	}
	t.Run("deadline applies to round robin", func(t *testing.T) {
		t.Parallel()
		// An unfinished upload keeps the response-header timer unarmed.
		body, upload := io.Pipe()
		defer upload.Close()
		var contacted atomic.Bool
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			contacted.Store(true)
			io.Copy(io.Discard, r.Body)
			upload.Close() // Release the transport's writer once the upstream connection closes.
		}))
		cfg := forwardDeadlineConfig(t, read, write, header, forward, upstream.URL)
		_, proxy := adversarialProxy(t, cfg)
		ctx, cancel := context.WithTimeout(t.Context(), read*time.Millisecond)
		defer cancel()
		stop := context.AfterFunc(ctx, func() { upload.Close() })
		defer stop()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/light", body)
		req.ContentLength = 1
		start := time.Now()
		serve(t, proxy, req, http.StatusBadGateway, "")
		checkForwardElapsed(t, "proxy handler exit", time.Since(start), forward, (forward+read)/2)
		if !contacted.Load() {
			t.Error("request did not reach the upstream")
		}
	})
	t.Run("client cancellation ends forwarding immediately", func(t *testing.T) {
		t.Parallel()
		const cancelHeader, cancelForward = read, write
		f := startForwardDeadlineTest(t, read, 2*write, cancelHeader, cancelForward, waitForCancel)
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
		canceled := time.Now()
		cancel()
		if err := awaitAdversarial(t, f.ctx, result, "client cancellation"); !errors.Is(err, context.Canceled) {
			t.Fatalf("client error = %v, want cancellation", err)
		}
		exit := f.checkExit(canceled, 0, header, nil)
		checkForwardElapsed(t, "proxy handler exit before header timeout", exit.Sub(start), 0, cancelHeader/2)
	})
	for _, tc := range []struct {
		name        string
		read, upper int
		disconnect  bool
	}{
		{"stalled client upload read timeout first", 420, (420 + forward) / 2, false},
		{"stalled client upload deadline first", read, (read + write) / 2, false},
		{"stalled client upload client disconnect", read, header, true},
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
				exit := f.checkExit(disconnected, 0, tc.upper, nil)
				checkForwardElapsed(t, "proxy handler exit before forwarding deadline", exit.Sub(start), 0, (forward+header)/2)
				return
			}
			readDeadline := f.readDeadline.Load()
			readStart := readDeadline.Add(-time.Duration(tc.read) * time.Millisecond)
			f.checkExit(readStart, tc.read, tc.upper, nil)
			if tc.read > forward {
				ended := awaitAdversarial(t, f.ctx, uploadEnded, "upstream upload cancellation")
				readAfter := int(readDeadline.Sub(start) / time.Millisecond)
				checkForwardElapsed(t, "upstream upload cancellation", ended.Sub(start), forward, (forward+readAfter)/2)
			}
		})
	}
	t.Run("chunked upload is buffered before the deadline starts", func(t *testing.T) {
		t.Parallel()
		const bufferFor = forward + (read-forward)/2
		f := new(forwardDeadlineTest)
		upstream := f.startUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if string(body) != "a" || err != nil {
				t.Errorf("upstream body = %q, error = %v, want a", body, err)
			}
			w.Header().Set("Connection", "close")
			io.WriteString(w, "ok")
		})
		synctest.Test(t, func(t *testing.T) {
			cfg := forwardDeadlineConfig(t, read, write, header, forward, upstream)
			f.startServer(t, cfg, httptest.NewTestServer(t, nil))
			body, upload := io.Pipe()
			defer upload.Close()
			req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, f.url, body)
			if err != nil {
				t.Fatal(err)
			}
			reply := make(chan adversarialResponse, 1)
			go func() {
				res, err := f.client.Do(req)
				if err != nil {
					reply <- adversarialResponse{err: err}
					return
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				reply <- adversarialResponse{status: res.StatusCode, body: string(body), err: err}
			}()
			if _, err := io.WriteString(upload, "a"); err != nil {
				t.Fatal(err)
			}
			start := f.startTime()
			synctest.Sleep(bufferFor * time.Millisecond)
			if got := f.calls.Load(); got != 0 {
				t.Fatalf("upstream contacts during buffering = %d, want 0", got)
			}
			upload.Close()
			res := awaitAdversarial(t, f.ctx, reply, "reply after chunked upload")
			if res.status != http.StatusOK || res.body != "ok" || res.err != nil {
				t.Fatalf("reply = %d %q, error = %v, want 200 ok", res.status, res.body, res.err)
			}
			f.checkExit(start, bufferFor, (bufferFor+read)/2, nil)
		})
	})
	for _, tc := range []struct {
		name                  string
		size, expected, upper int
	}{
		{"backend ignores small upload until header timeout", 64, header, (header + forward) / 2},
		{"backend ignores large upload until deadline", largeBody, forward, (forward + read) / 2},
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
		checkForwardElapsed(t, "upstream cancellation", canceled.Sub(start), forward, (forward+write)/2)
		writeStart := f.writeDeadline.Load().Add(-write * time.Millisecond)
		f.checkExit(writeStart, write, int(activeWorkTimeout/time.Millisecond)/2, http.ErrAbortHandler)
		failed := awaitAdversarial(t, f.ctx, f.writeErrors, "downstream write failure")
		var netErr net.Error
		if !errors.As(failed.err, &netErr) || !netErr.Timeout() {
			t.Errorf("write error = %v, want network timeout", failed.err)
		}
		if !failed.started.Before(start.Add(forward*time.Millisecond)) || !canceled.Before(failed.ended) {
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
	t             *testing.T
	ctx           context.Context
	url           string
	client        *http.Client
	server        *httptest.Server
	backend       *Backend
	registry      *Registry
	policy        *lrtRecordingPolicy
	started       chan time.Time
	exited        chan forwardExit
	contacted     chan struct{}
	calls         atomic.Int64
	writeErrors   chan forwardWriteFailure
	readDeadline  atomic.Pointer[time.Time]
	writeDeadline atomic.Pointer[time.Time]
}

func startForwardDeadlineTest(t *testing.T, read, write, header, forward int, upstreamHandler http.HandlerFunc) *forwardDeadlineTest {
	t.Helper()
	f := new(forwardDeadlineTest)
	upstream := f.startUpstream(t, upstreamHandler)
	cfg := forwardDeadlineConfig(t, read, write, header, forward, upstream)
	f.startServer(t, cfg, httptest.NewUnstartedServer(nil))
	return f
}

func (f *forwardDeadlineTest) startUpstream(t *testing.T, upstreamHandler http.HandlerFunc) string {
	t.Helper()
	f.contacted = make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.calls.Add(1) == 1 {
			close(f.contacted)
		}
		upstreamHandler(w, r)
	}))
	t.Cleanup(upstream.Close)
	return upstream.URL
}

func forwardDeadlineConfig(t *testing.T, read, write, header, forward int, upstreamURL string) Config {
	t.Helper()
	input := strings.NewReplacer(
		`"server":{"read_header_timeout_ms":5000,"read_timeout_ms":10000,"write_timeout_ms":30000`,
		fmt.Sprintf(`"server":{"read_header_timeout_ms":%d,"read_timeout_ms":%d,"write_timeout_ms":%d`, read, read, write),
		`"response_header_timeout_ms":10000`,
		fmt.Sprintf(`"response_header_timeout_ms":%d,"forward_deadline_ms":%d`, header, forward),
		`"max_request_bytes":1048576`, `"max_request_bytes":67108864`,
		"http://worker1:8080", upstreamURL,
	).Replace(routerConfig)
	cfg, err := LoadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backends = cfg.Backends[:1]
	return cfg
}

func (f *forwardDeadlineTest) newProxy(t *testing.T, cfg Config) http.Handler {
	t.Helper()
	f.backend = cfg.Backends[0]
	f.registry = NewRegistry(cfg.Backends)
	setEligible(t, f.registry, f.backend, true)
	f.policy = &lrtRecordingPolicy{NewLeastResponseTime(f.registry, cfg.LRTEWMAAlpha), make(chan lrtSample, 4)}
	f.t = t
	return NewProxy(cfg, f.registry, f.policy)
}

func (f *forwardDeadlineTest) startServer(t *testing.T, cfg Config, server *httptest.Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	t.Cleanup(cancel)
	f.ctx = ctx
	f.started = make(chan time.Time, 1)
	f.exited = make(chan forwardExit, 1)
	f.writeErrors = make(chan forwardWriteFailure, 1)
	proxy := f.newProxy(t, cfg)
	server.Config = NewServer(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.started <- time.Now()
		defer func() {
			p := recover()
			f.exited <- forwardExit{time.Now(), p, f.registry.Active(f.backend.Name)}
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
	if server.Listener != nil {
		server.Listener = forwardDeadlineListener{server.Listener, f}
		server.Start()
		t.Cleanup(server.Close)
	}
	f.server = server
	f.client = server.Client()
	f.client.Timeout = activeWorkTimeout
	f.url = server.URL + "/light"
}

type forwardDeadlineListener struct {
	net.Listener
	test *forwardDeadlineTest
}

func (l forwardDeadlineListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return forwardDeadlineConn{conn, l.test}, nil
}

type forwardDeadlineConn struct {
	net.Conn
	test *forwardDeadlineTest
}

func (c forwardDeadlineConn) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		c.test.readDeadline.Store(&deadline)
	}
	return c.Conn.SetReadDeadline(deadline)
}

func (c forwardDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		c.test.writeDeadline.Store(&deadline)
	}
	return c.Conn.SetWriteDeadline(deadline)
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

func (f *forwardDeadlineTest) checkExit(start time.Time, expected, upper int, wantPanic any) time.Time {
	f.t.Helper()
	exit := awaitAdversarial(f.t, f.ctx, f.exited, "proxy handler exit")
	checkForwardElapsed(f.t, "proxy handler exit", exit.at.Sub(start), expected, upper)
	if exit.panicValue != wantPanic {
		f.t.Errorf("proxy panic = %v, want %v", exit.panicValue, wantPanic)
	}
	f.checkIdle(exit.active)
	return exit.at
}

func (f *forwardDeadlineTest) checkIdle(active int) {
	f.t.Helper()
	if active != 0 {
		f.t.Errorf("active after handler exit = %d, want 0", active)
	}
	if got := f.calls.Load(); got != 1 {
		f.t.Errorf("upstream contacts = %d, want 1", got)
	}
}

func checkForwardElapsed(t *testing.T, event string, elapsed time.Duration, expected, upper int) {
	t.Helper()
	lower := time.Duration(expected) * time.Millisecond
	limit := time.Duration(upper) * time.Millisecond
	if elapsed < lower || elapsed >= limit {
		t.Errorf("%s after %v, want [%v, %v)", event, elapsed, lower, limit)
	}
}
