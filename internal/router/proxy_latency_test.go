package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type lrtSample struct {
	class   Class
	backend *Backend
	latency time.Duration
}

type lrtRecordingPolicy struct {
	*LeastResponseTime
	samples chan lrtSample
}

func (p *lrtRecordingPolicy) Observe(class Class, backend *Backend, latency time.Duration) {
	p.LeastResponseTime.Observe(class, backend, latency)
	p.samples <- lrtSample{class, backend, latency}
}

func TestLRTProxyObservation(t *testing.T) {
	for _, tt := range []struct {
		name, path                               string
		status                                   int
		want                                     int
		earlyHints, abort, truncated, noEligible bool
	}{
		{name: "success", status: http.StatusOK, want: http.StatusOK},
		{name: "no body", status: http.StatusNoContent, want: http.StatusNoContent},
		{name: "redirect", status: http.StatusTemporaryRedirect, want: http.StatusTemporaryRedirect},
		{name: "informational then client error", earlyHints: true, status: http.StatusNotFound, want: http.StatusNotFound},
		{name: "server error", earlyHints: true, status: http.StatusInternalServerError, want: http.StatusInternalServerError},
		{name: "transport error", abort: true, want: http.StatusBadGateway},
		{name: "refused upgrade", status: http.StatusSwitchingProtocols, want: http.StatusBadGateway},
		{name: "copy failure", status: http.StatusOK, want: http.StatusOK, truncated: true},
		{name: "unmapped route", path: "/unmapped", want: http.StatusNotFound},
		{name: "oversized request", want: http.StatusRequestEntityTooLarge},
		{name: "no eligible backend", noEligible: true, want: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			reached := make(chan struct{}, 1)
			drop := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached <- struct{}{}
				if tt.abort {
					panic(http.ErrAbortHandler)
				}
				if tt.earlyHints {
					w.WriteHeader(http.StatusEarlyHints)
				}
				if tt.status == http.StatusSwitchingProtocols {
					w.Header().Set("Connection", "Upgrade")
					w.Header().Set("Upgrade", "websocket")
				}
				if tt.truncated {
					w.Header().Set("Content-Length", "20")
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tt.status)
				if tt.status != http.StatusNoContent && tt.status != http.StatusSwitchingProtocols {
					_, _ = io.WriteString(w, "reply")
				}
				if tt.truncated {
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
						return
					}
					select {
					case <-drop:
					case <-ctx.Done():
					}
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			path := tt.path
			if path == "" {
				path = "/cpu"
			}
			var body io.Reader
			if tt.want == http.StatusRequestEntityTooLarge {
				cfg.Server.MaxRequestBytes = 1
				body = strings.NewReader("over limit")
			}
			proxy, policy, exited := startLRTProxy(t, ctx, cfg, !tt.noEligible)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL+path, body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := proxy.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if tt.truncated {
				partial := make([]byte, len("reply"))
				if _, err := io.ReadFull(resp.Body, partial); err != nil || string(partial) != "reply" {
					t.Fatalf("partial response = %q, %v, want reply", partial, err)
				}
				close(drop)
			}
			_, readErr := io.ReadAll(resp.Body)
			if resp.StatusCode != tt.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.want)
			}

			var wantPanic any
			if tt.truncated {
				wantPanic = http.ErrAbortHandler
				if !errors.Is(readErr, io.ErrUnexpectedEOF) {
					t.Errorf("body error = %v, want unexpected EOF", readErr)
				}
			} else if readErr != nil {
				t.Error(readErr)
			}
			checkAdversarialExit(t, ctx, exited, wantPanic)
			if tt.status == 0 && !tt.abort {
				select {
				case <-reached:
					t.Error("rejected request reached upstream")
				default:
				}
			}
			if tt.status > 0 && tt.status < 500 && tt.status != http.StatusSwitchingProtocols && !tt.truncated {
				checkLRTSample(t, policy, cfg.Backends[0], ClassCPU)
			}
			checkNoLRTSample(t, policy)
		})
	}
}

func TestLRTProxyStreamingAndCancellation(t *testing.T) {
	for _, cancelClient := range []bool{false, true} {
		name := "observe after complete stream"
		if cancelClient {
			name = "cancelled stream"
		}
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer stop()
			started := make(chan time.Time, 1)
			finish := make(chan struct{})
			cancelled := make(chan struct{})
			const prefix, suffix = "first", "last"
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				started <- time.Now()
				_, _ = io.WriteString(w, prefix)
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-finish:
					_, _ = io.WriteString(w, suffix)
				case <-r.Context().Done():
					close(cancelled)
				case <-ctx.Done():
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			proxy, policy, exited := startLRTProxy(t, ctx, cfg, true)
			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			resp, err := getActiveWorkResponse(requestCtx, proxy, "/light")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			first := make([]byte, len(prefix))
			if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != prefix {
				t.Fatalf("first chunk = %q, %v, want %q", first, err, prefix)
			}
			checkNoLRTSample(t, policy)
			if cancelClient {
				cancel()
				awaitActiveWorkSignal(t, ctx, cancelled, "upstream observed client cancellation")
				awaitAdversarial(t, ctx, exited, "cancelled proxy handler exit")
			} else {
				blockedFor := time.Since(awaitAdversarial(t, ctx, started, "upstream stream start"))
				close(finish)
				if rest, err := io.ReadAll(resp.Body); string(rest) != suffix || err != nil {
					t.Fatalf("last chunk = %q, %v, want %q", rest, err, suffix)
				}
				checkAdversarialExit(t, ctx, exited, nil)
				if got := checkLRTSample(t, policy, cfg.Backends[0], ClassLight); got < blockedFor {
					t.Errorf("sample = %v, want at least %v spent streaming", got, blockedFor)
				}
			}
			checkNoLRTSample(t, policy)
		})
	}
}

func TestLRTProxyIncompleteDirectCall(t *testing.T) {
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "reply")
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	for _, writeErr := range []error{io.ErrClosedPipe, nil} {
		name := "downstream write error"
		if writeErr == nil {
			name = "cancel on final write"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reg := NewRegistry(cfg.Backends)
			setEligible(t, reg, cfg.Backends[0], true)
			policy := &lrtRecordingPolicy{NewLeastResponseTime(reg, cfg.LRTEWMAAlpha), make(chan lrtSample, 1)}
			rec := httptest.NewRecorder()
			w := lrtTestWriter{rec, func(p []byte) (int, error) {
				if writeErr != nil {
					return 0, writeErr
				}
				n, err := rec.Write(p)
				cancel()
				return n, err
			}}
			NewProxy(cfg, reg, policy).ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/light", nil))
			if rec.Code != http.StatusOK || (writeErr == nil && rec.Body.String() != "reply") {
				t.Errorf("response = %d %q", rec.Code, rec.Body.String())
			}
			checkNoLRTSample(t, policy)
		})
	}
}

type lrtTestWriter struct {
	*httptest.ResponseRecorder
	write func([]byte) (int, error)
}

func (w lrtTestWriter) Write(p []byte) (int, error) { return w.write(p) }

func startLRTProxy(t *testing.T, ctx context.Context, cfg Config, eligible bool) (*httptest.Server, *lrtRecordingPolicy, <-chan any) {
	t.Helper()
	reg := NewRegistry(cfg.Backends)
	setEligible(t, reg, cfg.Backends[0], eligible)
	policy := &lrtRecordingPolicy{NewLeastResponseTime(reg, cfg.LRTEWMAAlpha), make(chan lrtSample, 4)}
	exited := make(chan any, 1)
	proxy := startActiveWorkServer(t, observeAdversarialExit(ctx, NewProxy(cfg, reg, policy), exited))
	return proxy, policy, exited
}

func checkLRTSample(t *testing.T, policy *lrtRecordingPolicy, backend *Backend, class Class) time.Duration {
	t.Helper()
	select {
	case got := <-policy.samples:
		if got.backend != backend || got.class != class || got.latency <= 0 {
			t.Fatalf("sample = %+v, want backend %s, class %s, positive latency", got, backend.Name, class)
		}
		return got.latency
	default:
		t.Fatal("completed response was not observed")
		return 0
	}
}

func checkNoLRTSample(t *testing.T, policy *lrtRecordingPolicy) {
	t.Helper()
	select {
	case got := <-policy.samples:
		t.Fatalf("unexpected sample %+v", got)
	default:
	}
}
