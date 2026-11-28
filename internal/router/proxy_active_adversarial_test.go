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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestActiveWorkReleaseAdversarialFinalWrite(t *testing.T) {
	t.Parallel()
	const payload = "final write"
	for _, writerPanics := range []bool{false, true} {
		t.Run(fmt.Sprintf("writer_panics=%t", writerPanics), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				io.WriteString(w, payload)
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			reg, forward := adversarialProxy(t, cfg)
			name := cfg.Backends[0].Name
			defer reg.Reserve(name)()

			writing, finish := make(chan struct{}), make(chan struct{})
			exited := make(chan any, 1)
			writerPanic := errors.New("downstream writer panic")
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				copied := 0
				forward.ServeHTTP(&adversarialWriter{ResponseWriter: w, write: func(p []byte) (int, error) {
					copied += len(p)
					if copied < len(payload) {
						return w.Write(p)
					}
					close(writing)
					select {
					case <-finish:
					case <-ctx.Done():
						return 0, ctx.Err()
					}
					if writerPanics {
						panic(writerPanic)
					}
					return w.Write(p)
				}}, r)
			})
			proxy := httptest.NewUnstartedServer(observeAdversarialExit(ctx, handler, exited))
			proxy.Config.ErrorLog = log.New(io.Discard, "", 0)
			proxy.Start()
			t.Cleanup(proxy.Close)
			result := make(chan adversarialResponse, 1)
			go func() { result <- readAdversarialResponse(ctx, proxy) }()

			awaitActiveWorkSignal(t, ctx, writing, "final body write")
			checkActiveWork(t, reg, name, 2)
			close(finish)
			got := awaitAdversarial(t, ctx, result, "client result")
			var wantPanic any
			if writerPanics {
				wantPanic = writerPanic
				if !errors.Is(got.err, io.EOF) {
					t.Errorf("client error = %v, want EOF after writer panic", got.err)
				}
			} else if got.err != nil || got.status != http.StatusOK || got.body != payload {
				t.Errorf("client response = %+v, want 200 with %q", got, payload)
			}
			checkAdversarialExit(t, ctx, exited, wantPanic)
			checkActiveWork(t, reg, name, 1)
		})
	}
}

func TestActiveWorkReleaseAdversarialLargeResponse(t *testing.T) {
	t.Parallel()
	const responseSize = 32 << 20
	const socketBuffer = 4 << 10
	for _, name := range []string{"write_timeout", "client_disconnect"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			writing, start := make(chan struct{}), make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-start:
				case <-r.Context().Done():
					return
				case <-ctx.Done():
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(responseSize))
				block := bytes.Repeat([]byte("x"), 32<<10)
				for sent := 0; sent < responseSize; sent += len(block) {
					if _, err := w.Write(block); err != nil {
						return
					}
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			reg, forward := adversarialProxy(t, cfg)
			backend := cfg.Backends[0].Name
			defer reg.Reserve(backend)()
			var firstWrite sync.Once
			writeErr := make(chan error, 1)
			exited := make(chan any, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forward.ServeHTTP(&adversarialWriter{ResponseWriter: w, write: func(p []byte) (int, error) {
					firstWrite.Do(func() { close(writing) })
					n, err := w.Write(p)
					if err != nil {
						select {
						case writeErr <- err:
						case <-ctx.Done():
						}
					}
					return n, err
				}}, r)
			})
			proxy := httptest.NewUnstartedServer(observeAdversarialExit(ctx, handler, exited))
			if name == "write_timeout" {
				proxy.Config.WriteTimeout = activeWorkTimeout / 10
			}
			proxy.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
				if err := conn.(*net.TCPConn).SetWriteBuffer(socketBuffer); err != nil {
					t.Error(err)
				}
				return ctx
			}
			proxy.Start()
			t.Cleanup(proxy.Close)

			conn := dialAdversarial(t, ctx, proxy)
			if err := conn.SetReadBuffer(socketBuffer); err != nil {
				t.Fatal(err)
			}
			writeAdversarial(t, conn, "GET /light HTTP/1.1\r\nHost: proxy\r\nConnection: close\r\n\r\n")
			close(start)
			awaitActiveWorkSignal(t, ctx, writing, "downstream body write")
			res := readAdversarialWire(t, bufio.NewReader(conn))
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK || res.ContentLength != responseSize {
				t.Fatalf("response = %d, length %d", res.StatusCode, res.ContentLength)
			}
			if _, err := io.CopyN(io.Discard, res.Body, 1); err != nil {
				t.Fatal(err)
			}
			checkActiveWork(t, reg, backend, 2)
			if name == "client_disconnect" {
				conn.Close()
			} else {
				// Leave TCP open without reading until a server-side write times out.
				err := awaitAdversarial(t, ctx, writeErr, "downstream write failure")
				var netErr net.Error
				if !errors.As(err, &netErr) || !netErr.Timeout() {
					t.Errorf("write error = %v, want a network timeout", err)
				}
			}
			checkAdversarialExit(t, ctx, exited, http.ErrAbortHandler)
			checkActiveWork(t, reg, backend, 1)
		})
	}
}

func TestActiveWorkReleaseAdversarialCancelRace(t *testing.T) {
	t.Parallel()
	const rounds = 64
	const prefix, suffix = "before|", "after"
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	gates := make(chan chan struct{}, 1)
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finish := make(chan struct{})
		select {
		case gates <- finish:
		case <-ctx.Done():
			return
		}
		io.WriteString(w, prefix)
		w.(http.Flusher).Flush()
		select {
		case <-finish:
			io.WriteString(w, suffix)
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	reg, forward := adversarialProxy(t, cfg)
	name := cfg.Backends[0].Name
	defer reg.Reserve(name)()
	exited := make(chan any, 1)
	proxy := startActiveWorkServer(t, observeAdversarialExit(ctx, forward, exited))
	for i := range rounds {
		func() {
			requestCtx, abort := context.WithCancel(ctx)
			defer abort()
			res, err := getActiveWorkResponse(requestCtx, proxy, "/light")
			if err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("round %d: status = %d, want 200", i, res.StatusCode)
			}
			finish := awaitAdversarial(t, ctx, gates, "upstream completion gate")
			first := make([]byte, len(prefix))
			if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != prefix {
				t.Fatalf("round %d: prefix = %q, error %v", i, first, err)
			}
			checkActiveWork(t, reg, name, 2)
			race := make(chan struct{})
			go func() {
				<-race
				abort()
			}()
			close(race)
			close(finish)
			body, err := io.ReadAll(res.Body)
			switch {
			case err == nil && string(body) == suffix:
			case (errors.Is(err, context.Canceled) || errors.Is(err, io.ErrUnexpectedEOF)) && strings.HasPrefix(suffix, string(body)):
			default:
				t.Errorf("round %d: suffix = %q, read error %v", i, body, err)
			}
			if failure := awaitAdversarial(t, ctx, exited, "proxy exit"); failure != nil && failure != http.ErrAbortHandler {
				t.Errorf("round %d: unexpected panic %v", i, failure)
			}
			checkActiveWork(t, reg, name, 1)
		}()
	}
}

func TestActiveWorkReleaseAdversarialKnownLengthUpload(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"client_disconnect", "early_upstream_response"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const first, rest = "sent|", "remaining"
			const length = len(first) + len(rest)
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			received := make(chan struct{}, 1)
			readErr := make(chan error, 1)
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ContentLength != int64(length) {
					t.Errorf("upstream Content-Length = %d, want %d", r.ContentLength, length)
				}
				if name == "early_upstream_response" {
					controller := http.NewResponseController(w)
					if err := controller.EnableFullDuplex(); err != nil {
						t.Error(err)
						return
					}
					w.Header().Set("Content-Length", "0")
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					if err := controller.Flush(); err != nil {
						t.Error(err)
					}
					return
				}

				prefix := make([]byte, len(first))
				if _, err := io.ReadFull(r.Body, prefix); err != nil || string(prefix) != first {
					t.Errorf("upstream prefix = %q, read error %v", prefix, err)
					return
				}
				received <- struct{}{}
				_, err := io.Copy(io.Discard, r.Body)
				readErr <- err
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			reg, forward := adversarialProxy(t, cfg)
			backend := cfg.Backends[0].Name
			defer reg.Reserve(backend)()
			status := make(chan int, 1)
			exited := make(chan any, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forward.ServeHTTP(&adversarialHeaderWriter{ResponseWriter: w, header: func(code int) {
					if got := reg.Active(backend); got != 2 {
						t.Errorf("active while writing %d = %d, want 2", code, got)
					}
					select {
					case status <- code:
					case <-ctx.Done():
					}
				}}, r)
			})
			proxy := startActiveWorkServer(t, observeAdversarialExit(ctx, handler, exited))
			conn := dialAdversarial(t, ctx, proxy)
			writeAdversarial(t, conn, fmt.Sprintf("POST /light HTTP/1.1\r\nHost: proxy\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", length, first))
			if name == "client_disconnect" {
				awaitActiveWorkSignal(t, ctx, received, "partial body at upstream")
				checkActiveWork(t, reg, backend, 2)
				conn.Close()
				if err := awaitAdversarial(t, ctx, readErr, "upstream incomplete body"); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("upstream read error = %v, want unexpected EOF", err)
				}
			} else {
				if got := awaitAdversarial(t, ctx, status, "early upstream status"); got != http.StatusRequestEntityTooLarge {
					t.Fatalf("early status = %d, want 413", got)
				}
				writeAdversarial(t, conn, rest)
				res := readAdversarialWire(t, bufio.NewReader(conn))
				res.Body.Close()
				if res.StatusCode != http.StatusRequestEntityTooLarge {
					t.Errorf("client status = %d, want 413", res.StatusCode)
				}
			}
			checkAdversarialExit(t, ctx, exited, nil)
			checkActiveWork(t, reg, backend, 1)
		})
	}
}

func TestActiveWorkReleaseAdversarialChunkedUpload(t *testing.T) {
	t.Parallel()
	const first = "3\r\nabc\r\n"
	const last = "1\r\nd\r\n0\r\n\r\n"
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"aborted", http.StatusBadRequest},
		{"oversized", http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			var upstreamHits, picks atomic.Int32
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamHits.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			cfg.Server.MaxRequestBytes = int64(len("abc"))
			reg := NewRegistry(cfg.Backends)
			backend := cfg.Backends[0]
			setEligible(t, reg, backend, true)
			defer reg.Reserve(backend.Name)()
			rr := new(RoundRobin)
			policy := adversarialPolicy(func(class Class, eligible []*Backend) (*Backend, error) {
				picks.Add(1)
				return rr.Pick(class, eligible)
			})
			exited := make(chan any, 1)
			forward := NewProxy(cfg, reg, policy)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Body = &adversarialReadObserver{ReadCloser: r.Body, observe: func() {
					if got := reg.Active(backend.Name); got != 1 {
						t.Errorf("active during chunked-body validation = %d, want 1", got)
					}
				}}
				forward.ServeHTTP(w, r)
			})
			proxy := startActiveWorkServer(t, observeAdversarialExit(ctx, handler, exited))
			conn := dialAdversarial(t, ctx, proxy)
			writeAdversarial(t, conn, "POST /light HTTP/1.1\r\nHost: proxy\r\nConnection: close\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n")
			reader := bufio.NewReader(conn)
			res := readAdversarialWire(t, reader)
			res.Body.Close()
			if res.StatusCode != http.StatusContinue {
				t.Fatalf("first status = %d, want 100 while the proxy reads the chunked body", res.StatusCode)
			}
			checkActiveWork(t, reg, backend.Name, 1)
			writeAdversarial(t, conn, first)
			if tc.name == "aborted" {
				// End the upload without a terminating chunk, but keep reading the response.
				if err := conn.CloseWrite(); err != nil {
					t.Fatal(err)
				}
			} else {
				writeAdversarial(t, conn, last)
			}
			res = readAdversarialWire(t, reader)
			res.Body.Close()
			if res.StatusCode != tc.status {
				t.Errorf("client status = %d, want %d", res.StatusCode, tc.status)
			}
			checkAdversarialExit(t, ctx, exited, nil)
			checkActiveWork(t, reg, backend.Name, 1)
			if gotPicks, gotHits := picks.Load(), upstreamHits.Load(); gotPicks != 0 || gotHits != 0 {
				t.Errorf("rejected upload made %d picks and %d upstream requests, want neither", gotPicks, gotHits)
			}
		})
	}
}

func TestActiveWorkReleaseAdversarialUpstreamResponses(t *testing.T) {
	t.Parallel()
	const headLength = 17
	for _, tc := range []struct {
		name, method string
		status       int
	}{
		{"closed_before_headers", http.MethodGet, http.StatusBadGateway},
		{"malformed_header", http.MethodGet, http.StatusBadGateway},
		{"head", http.MethodHead, http.StatusOK},
		{"refused_upgrade", http.MethodGet, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.name {
				case "closed_before_headers":
					panic(http.ErrAbortHandler)
				case "malformed_header":
					conn, out, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					deadline, _ := ctx.Deadline()
					if err := conn.SetWriteDeadline(deadline); err != nil {
						t.Error(err)
						return
					}
					fmt.Fprint(out, "HTTP/1.1 200 OK\r\nMissing-Colon\r\n\r\n")
					if err := out.Flush(); err != nil {
						t.Error(err)
					}
				case "head":
					if r.Method != http.MethodHead {
						t.Errorf("upstream method = %s, want HEAD", r.Method)
					}
					w.Header().Set("Content-Length", strconv.Itoa(headLength))
					w.WriteHeader(http.StatusOK)
				case "refused_upgrade":
					w.Header().Set("Connection", "Upgrade")
					w.Header().Set("Upgrade", "websocket")
					w.WriteHeader(http.StatusSwitchingProtocols)
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			reg, forward := adversarialProxy(t, cfg)
			name := cfg.Backends[0].Name
			defer reg.Reserve(name)()
			exited := make(chan any, 1)
			writing := make(chan int, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forward.ServeHTTP(&activeWorkStatusWriter{ResponseWriter: w, observe: func() {
					select {
					case writing <- reg.Active(name):
					case <-ctx.Done():
					}
				}}, r)
			})
			proxy := startActiveWorkServer(t, observeAdversarialExit(ctx, handler, exited))
			req, err := http.NewRequestWithContext(ctx, tc.method, proxy.URL+"/light", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "refused_upgrade" {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
			}
			res, err := proxy.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if res.StatusCode != tc.status || len(body) != 0 || err != nil {
				t.Errorf("client response = %d %q, error %v, want %d with empty body", res.StatusCode, body, err, tc.status)
			}
			if tc.method == http.MethodHead && res.ContentLength != headLength {
				t.Errorf("HEAD Content-Length = %d, want %d", res.ContentLength, headLength)
			}
			if got := awaitAdversarial(t, ctx, writing, "client response headers"); got != 2 {
				t.Errorf("active while writing headers = %d, want 2", got)
			}
			checkAdversarialExit(t, ctx, exited, nil)
			checkActiveWork(t, reg, name, 1)
		})
	}
}

func TestActiveWorkReleaseAdversarialServerStop(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"close", "shutdown"} {
		t.Run(stop, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			entered, finish := make(chan struct{}, 1), make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case entered <- struct{}{}:
				case <-ctx.Done():
					return
				}
				select {
				case <-finish:
					w.WriteHeader(http.StatusNoContent)
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			reg, forward := adversarialProxy(t, cfg)
			name := cfg.Backends[0].Name
			defer reg.Reserve(name)()
			exited := make(chan any, 1)
			proxy := startActiveWorkServer(t, observeAdversarialExit(ctx, forward, exited))
			shutdown := make(chan struct{})
			proxy.Config.RegisterOnShutdown(func() { close(shutdown) })
			result := make(chan adversarialResponse, 1)
			go func() { result <- readAdversarialResponse(ctx, proxy) }()
			awaitActiveWorkSignal(t, ctx, entered, "in-flight upstream before server stop")
			checkActiveWork(t, reg, name, 2)

			stopped := make(chan error, 1)
			if stop == "close" {
				go func() { stopped <- proxy.Config.Close() }()
			} else {
				go func() { stopped <- proxy.Config.Shutdown(ctx) }()
				awaitActiveWorkSignal(t, ctx, shutdown, "graceful shutdown started")
				checkActiveWork(t, reg, name, 2)
				select {
				case err := <-stopped:
					t.Fatalf("Shutdown returned while upstream was blocked: %v", err)
				default:
				}
				close(finish)
			}
			if err := awaitAdversarial(t, ctx, stopped, "server stop"); err != nil {
				t.Fatal(err)
			}
			got := awaitAdversarial(t, ctx, result, "client result")
			if stop == "close" {
				if !errors.Is(got.err, io.EOF) {
					t.Errorf("client error = %v, want EOF after Close", got.err)
				}
			} else if got.err != nil || got.status != http.StatusNoContent {
				t.Errorf("client response = %+v, want 204 during Shutdown", got)
			}
			checkAdversarialExit(t, ctx, exited, nil)
			checkActiveWork(t, reg, name, 1)
		})
	}
}

func TestActiveWorkReleaseAdversarialEligibilityChurn(t *testing.T) {
	t.Parallel()
	const burst = 24
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	var finish [3]chan struct{}
	targets := make([]string, len(finish))
	arrivals := make(chan int, burst+len(finish))
	for i := range finish {
		finish[i] = make(chan struct{})
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case arrivals <- i:
			case <-ctx.Done():
				return
			}
			select {
			case <-finish[i]:
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			case <-ctx.Done():
			}
		}))
		targets[i] = upstream.URL
	}
	cfg := proxyTestConfig(t, targets...)
	reg, forward := adversarialProxy(t, cfg)
	var mu sync.Mutex
	inFlight := 0
	checkBounds := func() {
		t.Helper()
		total := 0
		for _, backend := range cfg.Backends {
			active := reg.Active(backend.Name)
			if active < 0 || active > inFlight {
				t.Errorf("backend %s active = %d with %d proxy handlers in flight", backend.Name, active, inFlight)
			}
			total += active
		}
		if total > inFlight {
			t.Errorf("active total = %d with %d proxy handlers in flight", total, inFlight)
		}
	}
	proxy := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		checkBounds()
		mu.Unlock()
		defer func() {
			mu.Lock()
			defer mu.Unlock()
			inFlight--
			checkBounds()
		}()
		forward.ServeHTTP(w, r)
	}))

	results := make(chan adversarialResponse, cap(arrivals))
	send := func() { results <- readAdversarialResponse(ctx, proxy) }
	for range finish {
		go send()
	}
	held := make([]int, len(finish))
	for range finish {
		held[awaitAdversarial(t, ctx, arrivals, "initial request held upstream")]++
	}
	for i, backend := range cfg.Backends {
		if held[i] != 1 {
			t.Fatalf("initial upstream distribution = %v, want one per backend", held)
		}
		checkActiveWork(t, reg, backend.Name, held[i])
	}

	toggled, stopToggling, togglerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(togglerDone)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for i := 0; ; i++ {
			backend := cfg.Backends[i%len(finish)]
			if err := reg.SetEligible(backend.Name, false); err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			checkBounds()
			mu.Unlock()
			if i == 0 {
				close(toggled)
			}
			select {
			case <-stopToggling:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if err := reg.SetEligible(backend.Name, true); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	awaitActiveWorkSignal(t, ctx, toggled, "first eligibility change")
	checkActiveWork(t, reg, cfg.Backends[0].Name, 1)
	for range burst {
		go send()
	}
	for range burst {
		held[awaitAdversarial(t, ctx, arrivals, "burst request held upstream")]++
	}
	close(stopToggling)
	awaitActiveWorkSignal(t, ctx, togglerDone, "eligibility toggler stop")
	for i, backend := range cfg.Backends {
		checkActiveWork(t, reg, backend.Name, held[i])
	}
	t.Logf("blocked requests per backend: %v", held)

	for i, backend := range cfg.Backends {
		setEligible(t, reg, backend, false)
		checkActiveWork(t, reg, backend.Name, held[i])
		close(finish[i])
		for range held[i] {
			if got := awaitAdversarial(t, ctx, results, "released client request"); got.err != nil || got.status != http.StatusNoContent {
				t.Errorf("client response = %+v, want 204", got)
			}
		}
		waitForActiveWork(t, ctx, reg, backend.Name, 0)
		held[i] = 0
		for j, other := range cfg.Backends {
			checkActiveWork(t, reg, other.Name, held[j])
		}
	}
}

type adversarialWriter struct {
	http.ResponseWriter
	write func([]byte) (int, error)
}

func (w *adversarialWriter) Write(p []byte) (int, error) { return w.write(p) }
func (w *adversarialWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type adversarialHeaderWriter struct {
	http.ResponseWriter
	header func(int)
}

func (w *adversarialHeaderWriter) WriteHeader(status int) {
	w.header(status)
	w.ResponseWriter.WriteHeader(status)
}

type adversarialReadObserver struct {
	io.ReadCloser
	observe func()
}

func (b *adversarialReadObserver) Read(p []byte) (int, error) {
	b.observe()
	defer b.observe()
	return b.ReadCloser.Read(p)
}

type adversarialPolicy func(Class, []*Backend) (*Backend, error)

func (p adversarialPolicy) Pick(class Class, eligible []*Backend) (*Backend, error) {
	return p(class, eligible)
}

func adversarialProxy(t *testing.T, cfg Config) (*Registry, http.Handler) {
	t.Helper()
	reg := NewRegistry(cfg.Backends)
	for _, backend := range cfg.Backends {
		setEligible(t, reg, backend, true)
	}
	return reg, NewProxy(cfg, reg, new(RoundRobin))
}

func observeAdversarialExit(ctx context.Context, next http.Handler, exited chan<- any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			failure := recover()
			select {
			case exited <- failure:
			case <-ctx.Done():
			}
			if failure != nil {
				panic(failure) // Keep the real http.Server's connection-abort behavior.
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func awaitAdversarial[T any](t *testing.T, ctx context.Context, events <-chan T, event string) T {
	t.Helper()
	select {
	case got := <-events:
		return got
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", event, ctx.Err())
		var zero T
		return zero
	}
}

func checkAdversarialExit(t *testing.T, ctx context.Context, exited <-chan any, want any) {
	t.Helper()
	if got := awaitAdversarial(t, ctx, exited, "proxy exit"); got != want {
		t.Errorf("proxy panic = %v, want %v", got, want)
	}
}

type adversarialResponse struct {
	status int
	body   string
	err    error
}

func readAdversarialResponse(ctx context.Context, proxy *httptest.Server) adversarialResponse {
	res, err := getActiveWorkResponse(ctx, proxy, "/light")
	if err != nil {
		return adversarialResponse{err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return adversarialResponse{status: res.StatusCode, body: string(body), err: err}
}

func dialAdversarial(t *testing.T, ctx context.Context, server *httptest.Server) *net.TCPConn {
	t.Helper()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	return conn.(*net.TCPConn)
}

func writeAdversarial(t *testing.T, conn net.Conn, wire string) {
	t.Helper()
	if _, err := io.WriteString(conn, wire); err != nil {
		t.Fatal(err)
	}
}

func readAdversarialWire(t *testing.T, reader *bufio.Reader) *http.Response {
	t.Helper()
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
