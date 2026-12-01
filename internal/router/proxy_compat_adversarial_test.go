package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"testing"
)

func TestPassiveAdversarialDisabledSelection(t *testing.T) {
	var targets []string
	for i := range 3 {
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, i)
		}))
		targets = append(targets, upstream.URL)
	}
	for _, tc := range []struct {
		name   string
		policy func(*Registry) Policy
	}{
		{"rr", func(*Registry) Policy { return new(RoundRobin) }},
		{"wrr", func(*Registry) Policy { return new(SmoothWRR) }},
		{"p2c", func(r *Registry) Policy { return NewPowerOfTwoChoices(r, 42) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := proxyTestConfig(t, targets...)
			actual, reference := NewRegistry(cfg.Backends), NewRegistry(cfg.Backends)
			for _, backend := range cfg.Backends {
				setEligible(t, actual, backend, true)
				setEligible(t, reference, backend, true)
			}
			defer actual.Reserve(cfg.Backends[2].Name)()
			defer reference.Reserve(cfg.Backends[2].Name)()
			h := NewProxy(cfg, actual, tc.policy(actual))
			baseline := tc.policy(reference)
			for i := range 18 {
				if i == 6 || i == 12 {
					setEligible(t, actual, cfg.Backends[1], i == 12)
					setEligible(t, reference, cfg.Backends[1], i == 12)
				}
				want, err := baseline.Pick(ClassLight, reference.Eligible())
				if err != nil {
					t.Fatal(err)
				}
				for index, backend := range cfg.Backends {
					if backend == want {
						serve(t, h, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, fmt.Sprint(index))
						break
					}
				}
			}
			checkActiveWork(t, actual, cfg.Backends[2].Name, 1)
		})
	}
}

func TestPassiveAdversarialResponseCompatibility(t *testing.T) {
	for _, consumerOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("consumer=%t", consumerOnly), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			release := make(chan struct{})
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead:
					w.Header().Set("Content-Length", "6")
					w.WriteHeader(http.StatusOK)
				case r.URL.RawQuery == "cached":
					w.Header().Set("ETag", `"v1"`)
					w.WriteHeader(http.StatusNotModified)
				default:
					w.Header().Set("Link", "</asset>; rel=preload")
					w.WriteHeader(http.StatusEarlyHints)
					w.Header().Del("Link")
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Trailer", "X-Checksum")
					_, _ = io.WriteString(w, "one")
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
						return
					}
					select {
					case <-release:
					case <-ctx.Done():
						return
					}
					_, _ = io.WriteString(w, "two")
					w.Header().Set("X-Checksum", "done")
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			reg := NewRegistry(cfg.Backends)
			backend := cfg.Backends[0]
			setEligible(t, reg, backend, true)
			exits := make(chan any, 4)
			outcomes := make(chan Outcome, 4)
			var options []ProxyOption
			if consumerOnly {
				options = append(options, WithOutcomeConsumer(func(o Outcome) { outcomes <- o }))
			}
			server := servePassiveAdversarial(t, cfg, NewProxy(cfg, reg, new(RoundRobin), options...), exits)
			informational := make(chan string, 4)
			trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, headers textproto.MIMEHeader) error {
				informational <- fmt.Sprintf("%d %s", code, headers.Get("Link"))
				return nil
			}}
			get := func(ctx context.Context, method, suffix string) *http.Response {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, method, server.URL+"/light"+suffix, nil)
				if err != nil {
					t.Fatal(err)
				}
				res, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { res.Body.Close() })
				return res
			}
			assertExit := func() {
				t.Helper()
				checkAdversarialExit(t, ctx, exits, nil)
				if consumerOnly {
					want := Outcome{ClassLight, backend, OutcomeSuccess}
					if got := awaitAdversarial(t, ctx, outcomes, "client-visible reply outcome"); got != want {
						t.Errorf("outcome = %+v, want %+v", got, want)
					}
				}
				if len(outcomes) != 0 {
					t.Fatal("more than one outcome")
				}
			}

			res := get(httptrace.WithClientTrace(ctx, trace), http.MethodGet, "")
			first := make([]byte, len("one"))
			if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "one" {
				t.Fatalf("flushed prefix = %q, %v", first, err)
			}
			close(release)
			rest, err := io.ReadAll(res.Body)
			if res.StatusCode != http.StatusOK || string(rest) != "two" || err != nil || res.Trailer.Get("X-Checksum") != "done" {
				t.Fatalf("stream = %d %q, %v, trailer %v", res.StatusCode, rest, err, res.Trailer)
			}
			if got := awaitAdversarial(t, ctx, informational, "early hints"); got != "103 </asset>; rel=preload" || len(informational) != 0 {
				t.Fatalf("early hints = %q", got)
			}
			assertExit()

			head := get(ctx, http.MethodHead, "")
			if body, err := io.ReadAll(head.Body); head.StatusCode != http.StatusOK || head.ContentLength != 6 || len(body) != 0 || err != nil {
				t.Fatalf("HEAD = %d length %d body %q, %v", head.StatusCode, head.ContentLength, body, err)
			}
			assertExit()

			cached := get(ctx, http.MethodGet, "?cached")
			if body, err := io.ReadAll(cached.Body); cached.StatusCode != http.StatusNotModified || cached.Header.Get("ETag") != `"v1"` || len(body) != 0 || err != nil {
				t.Fatalf("conditional response = %d %v body %q, %v", cached.StatusCode, cached.Header, body, err)
			}
			assertExit()
		})
	}
}
