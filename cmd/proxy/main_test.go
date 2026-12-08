package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/metrics"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestParseConfig(t *testing.T) {
	const config = "../../config/proxy.json"
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	withoutListen := filepath.Join(t.TempDir(), "proxy.json")
	body := strings.Replace(string(data), `"listen": "127.0.0.1:18080",`, "", 1)
	if body == string(data) {
		t.Fatal("could not remove listen from example config")
	}
	if err := os.WriteFile(withoutListen, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name         string
		args         []string
		listen, fail string
	}{
		{name: "required config", fail: "-config"},
		{name: "file address", args: []string{"-config", config}, listen: "127.0.0.1:18080"},
		{name: "override", args: []string{"-config", config, "-listen", "127.0.0.1:18081"}, listen: "127.0.0.1:18081"},
		{name: "flag only", args: []string{"-config", withoutListen, "-listen", "127.0.0.1:18080"}, listen: "127.0.0.1:18080"},
		{name: "missing address", args: []string{"-config", withoutListen}, fail: "listen"},
		{name: "empty override", args: []string{"-config", config, "-listen", ""}, fail: "listen"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := parseConfig(test.args)
			if test.fail != "" {
				if err == nil || !strings.Contains(err.Error(), test.fail) {
					t.Fatalf("error = %v, want %q", err, test.fail)
				}
				return
			}
			if err != nil || cfg.Listen != test.listen {
				t.Fatalf("listen = %q, error = %v, want %q", cfg.Listen, err, test.listen)
			}
		})
	}
}

func TestPolicyFlag(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want router.Policy
	}{
		{name: "default", want: new(router.RoundRobin)},
		{name: "rr", args: []string{"-policy", "rr"}, want: new(router.RoundRobin)},
		{name: "wrr", args: []string{"-policy", "wrr"}, want: new(router.SmoothWRR)},
		{name: "lr", args: []string{"-policy", "lr"}, want: new(router.LeastRequests)},
		{name: "lrt", args: []string{"-policy", "lrt"}, want: new(router.LeastResponseTime)},
		{name: "p2c", args: []string{"-policy", "p2c"}, want: new(router.PowerOfTwoChoices)},
		{name: "unknown", args: []string{"-policy", "other"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseConfig(append([]string{"-config", "../../config/proxy.json"}, tt.args...))
			if tt.want == nil {
				if err == nil || !strings.Contains(err.Error(), "rr, wrr, lr, lrt, lrt-decay, p2c, or halb") {
					t.Fatalf("invalid policy error = %v, want all supported values", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.newPolicy(router.NewRegistry(cfg.Backends))
			if reflect.TypeOf(got) != reflect.TypeOf(tt.want) {
				t.Errorf("policy = %T, want %T", got, tt.want)
			}
			wantName := tt.name
			if wantName == "default" {
				wantName = "rr"
			}
			if cfg.policy != wantName {
				t.Errorf("policy name = %q, want %q", cfg.policy, wantName)
			}
		})
	}
}

func TestFrozenConfigsWithEveryPolicy(t *testing.T) {
	files, err := filepath.Glob("../../config/frozen/*.json")
	if err != nil || len(files) != 11 {
		t.Fatalf("found %d frozen configs, want 11: %v", len(files), err)
	}
	for _, path := range files {
		for _, tc := range []struct {
			name string
			want router.Policy
		}{
			{"rr", new(router.RoundRobin)},
			{"wrr", new(router.SmoothWRR)},
			{"lr", new(router.LeastRequests)},
			{"lrt", new(router.LeastResponseTime)},
			{"lrt-decay", new(router.LRTDecay)},
			{"p2c", new(router.PowerOfTwoChoices)},
			{"halb", new(router.HALB)},
		} {
			t.Run(filepath.Base(path)+"/"+tc.name, func(t *testing.T) {
				cfg, err := parseConfig([]string{"-config", path, "-policy", tc.name})
				if err != nil {
					t.Fatal(err)
				}
				got := cfg.newPolicy(router.NewRegistry(cfg.Backends))
				if cfg.policy != tc.name || reflect.TypeOf(got) != reflect.TypeOf(tc.want) {
					t.Fatalf("policy = %s (%T), want %s (%T)", cfg.policy, got, tc.name, tc.want)
				}
			})
		}
	}
}

func TestHALBPolicyFlag(t *testing.T) {
	if _, err := parseConfig([]string{"-config", writeNoHALBConfig(t), "-policy", "halb"}); err == nil ||
		!strings.Contains(err.Error(), "-policy halb requires a halb config block") {
		t.Fatalf("missing HALB config error = %v", err)
	}

	cfg, err := parseConfig([]string{"-config", writeHALBConfig(t), "-policy", "halb", "-seed", "0"})
	if err != nil {
		t.Fatal(err)
	}
	reg := router.NewRegistry(cfg.Backends)
	policy, ok := cfg.newPolicy(reg).(*router.HALB)
	if !ok || cfg.policy != "halb" || cfg.seed != 0 {
		t.Fatalf("policy = %T (%q), seed = %d, want HALB seed 0", cfg.newPolicy(reg), cfg.policy, cfg.seed)
	}
	for _, b := range cfg.Backends {
		reg.SetCPU(b.Name, 0, time.Now())
	}
	want := router.NewPowerOfTwoChoices(reg, 0)
	for range 24 {
		got, err := policy.Pick(router.ClassLight, cfg.Backends)
		first, _ := want.Pick(router.ClassLight, cfg.Backends)
		if err != nil || got != first {
			t.Fatalf("picked %v, error = %v, want first draw %v", got, err, first)
		}
	}
}

func writeHALBConfig(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../config/proxy.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "proxy.json")
	body := strings.Replace(string(data), `"halb": {"reference_latency_ms": {"light": 2, "cpu": 7, "io": 25}, "capacity_units": 17}`,
		`"halb":{"reference_latency_ms":{"light":1,"cpu":2,"io":3},"capacity_units":5}`, 1)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeNoHALBConfig(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../config/proxy.json")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(data), "  \"halb\": {\"reference_latency_ms\": {\"light\": 2, \"cpu\": 7, \"io\": 25}, \"capacity_units\": 17},\n", "", 1)
	path := filepath.Join(t.TempDir(), "proxy.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProxyHALBFallbackMetric(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "backend reply")
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	path := writeHALBConfig(t)
	for _, policy := range []string{"halb", "rr"} {
		t.Run(policy, func(t *testing.T) {
			cfg, err := parseConfig([]string{"-config", path, "-policy", policy})
			if err != nil {
				t.Fatal(err)
			}
			reg := router.NewRegistry(cfg.Backends)
			checker := health.NewChecker(cfg.Backends, reg, nil)
			old := time.Now().Add(-6*time.Second - time.Nanosecond)
			for _, b := range cfg.Backends {
				b.URL = target
				if err := reg.SetEligible(b.Name, true); err != nil {
					t.Fatal(err)
				}
				reg.SetCPU(b.Name, 0, old)
			}
			handler := newProxyHandler(cfg, reg, checker, nil)
			get := func(path string) string {
				t.Helper()
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
				if res.Code != http.StatusOK {
					t.Fatalf("GET %s returned %d: %s", path, res.Code, res.Body)
				}
				return res.Body.String()
			}
			const metric = "proxy_halb_fallback_total"
			for count := range 3 {
				body := get(metrics.Path)
				if policy == "halb" {
					sample := fmt.Sprintf("\n%s %d\n", metric, count)
					if !strings.Contains(body, "# TYPE "+metric+" counter\n") || !strings.Contains(body, sample) {
						t.Errorf("scrape lacks counter sample %q", strings.TrimSpace(sample))
					}
				} else if strings.Contains(body, metric) {
					t.Errorf("%s exports %s", policy, metric)
				}
				if count < 2 && get("/light") != "backend reply" {
					t.Fatal("proxy did not return the upstream reply")
				}
			}
		})
	}
}

func TestSeedFlag(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		seed uint64
	}{
		{name: "default", seed: 1},
		{"zero", []string{"-seed", "0"}, 0},
		{"explicit uint64", []string{"-seed", "18446744073709551615"}, 1<<64 - 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseConfig(append([]string{"-config", "../../config/proxy.json", "-policy", "p2c"}, tt.args...))
			if err != nil || cfg.seed != tt.seed {
				t.Fatalf("seed = %d, error = %v, want %d", cfg.seed, err, tt.seed)
			}
			reg := router.NewRegistry(cfg.Backends)
			gotPolicy := cfg.newPolicy(reg)
			wantPolicy := router.NewPowerOfTwoChoices(reg, tt.seed)
			for range 24 {
				got, err := gotPolicy.Pick(router.ClassLight, cfg.Backends)
				want, _ := wantPolicy.Pick(router.ClassLight, cfg.Backends)
				if err != nil || got != want {
					t.Fatalf("seed %d picked %v, error = %v, want %v", tt.seed, got, err, want)
				}
			}
		})
	}
	if _, err := parseConfig([]string{"-seed", "-1"}); err == nil || !strings.Contains(err.Error(), "-seed") {
		t.Fatalf("negative seed error = %v, want -seed", err)
	}
}

func TestOmittedWeightDefaultsToOne(t *testing.T) {
	cfg, err := parseConfig([]string{"-config", "../../config/proxy.json"})
	if err != nil {
		t.Fatal(err)
	}
	for _, backend := range cfg.Backends {
		if backend.Weight != 1 {
			t.Errorf("backend %q weight = %d, want 1", backend.Name, backend.Weight)
		}
	}
}

func TestComposeConfigParity(t *testing.T) {
	host, err := parseConfig([]string{"-config", "../../config/proxy.json"})
	if err != nil {
		t.Fatal(err)
	}
	compose, err := parseConfig([]string{"-config", "../../config/proxy.compose.json"})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(compose.Routes, host.Routes) {
		t.Errorf("Compose routes = %v, want %v", compose.Routes, host.Routes)
	}
	if compose.Server != host.Server {
		t.Errorf("Compose server = %+v, want %+v", compose.Server, host.Server)
	}
	if compose.Transport != host.Transport {
		t.Errorf("Compose transport = %+v, want %+v", compose.Transport, host.Transport)
	}
	if compose.LRTEWMAAlpha != host.LRTEWMAAlpha {
		t.Errorf("Compose EWMA factor = %g, want %g", compose.LRTEWMAAlpha, host.LRTEWMAAlpha)
	}
	if !reflect.DeepEqual(compose.HALB, host.HALB) {
		t.Errorf("Compose HALB config = %+v, want %+v", compose.HALB, host.HALB)
	}
	if compose.Listen != ":8080" {
		t.Errorf("Compose listen = %q, want :8080", compose.Listen)
	}

	wantURLs := [...]string{"http://worker1:8080", "http://worker2:8080", "http://worker3:8080"}
	if len(compose.Backends) != len(wantURLs) || len(host.Backends) != len(wantURLs) {
		t.Fatalf("backend counts: Compose=%d host=%d, want %d each", len(compose.Backends), len(host.Backends), len(wantURLs))
	}
	for i, backend := range compose.Backends {
		if backend.Name != host.Backends[i].Name || backend.URL.String() != wantURLs[i] {
			t.Errorf("Compose backend %d = %s %s, want %s %s", i, backend.Name, backend.URL, host.Backends[i].Name, wantURLs[i])
		}
		if backend.Weight != host.Backends[i].Weight {
			t.Errorf("Compose backend %d weight = %d, want %d", i, backend.Weight, host.Backends[i].Weight)
		}
	}
}

func TestTwoWorkerConfig(t *testing.T) {
	read := func(path string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var config map[string]any
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
		return config
	}
	compose := read("../../config/proxy.compose.json")
	two := read("../../config/proxy.two-workers.json")
	if _, exists := two["passive_health"]; exists {
		t.Fatal("two-worker config must not enable passive health")
	}
	composeBackends := compose["backends"].([]any)
	if len(composeBackends) != 3 {
		t.Fatalf("compose backends = %d, want 3", len(composeBackends))
	}
	compose["backends"] = composeBackends[:2]
	if !reflect.DeepEqual(two, compose) {
		t.Fatalf("two-worker config differs beyond removing worker3:\n got: %#v\nwant: %#v", two, compose)
	}
}

func TestAssignmentLogFlag(t *testing.T) {
	const config = "../../config/proxy.json"
	for args, want := range map[string]bool{"": false, "-assignment-log": true, "-assignment-log=false": false, "-assignment-log=true": true} {
		cfg, err := parseConfig(append([]string{"-config", config}, strings.Fields(args)...))
		if err != nil || cfg.assignmentLog != want {
			t.Errorf("%q: assignment log = %v, error = %v, want %v", args, cfg.assignmentLog, err, want)
		}
	}
}

// A route on /metrics would never be reached: the proxy serves that path itself.
func TestMetricsPathIsNotARoute(t *testing.T) {
	data, err := os.ReadFile("../../config/proxy.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "proxy.json")
	body := strings.Replace(string(data), `"/light"`, `"/metrics"`, 1)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseConfig([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "/metrics") {
		t.Fatalf("error = %v, want a /metrics route rejected", err)
	}
}

type slowStartProbeTransport func(*http.Request) (*http.Response, error)

func (f slowStartProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSlowStartProxyReadiness(t *testing.T) {
	path := writeHALBConfig(t)
	for _, name := range []string{"halb", "rr", "wrr", "lr", "lrt", "p2c"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := parseConfig([]string{"-config", path, "-policy", name})
				if err != nil {
					t.Fatal(err)
				}
				cfg.Backends = cfg.Backends[:2]
				a, b := cfg.Backends[0], cfg.Backends[1]
				reg := router.NewRegistry(cfg.Backends)
				defer reg.Reserve(b.Name)()
				policy, baseline := cfg.newPolicy(reg), cfg.newPolicy(reg)
				cfg.newPolicy = func(*router.Registry) router.Policy { return policy }

				var ready atomic.Bool
				ready.Store(true)
				checker := health.NewChecker(cfg.Backends, reg, slowStartProbeTransport(func(req *http.Request) (*http.Response, error) {
					status := http.StatusOK
					if !ready.Load() && req.URL.Host == a.URL.Host {
						status = http.StatusServiceUnavailable
					}
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				}))
				newProxyHandler(cfg, reg, checker, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go checker.Run(ctx)
				synctest.Wait()

				check := func(halbWant *router.Backend) {
					t.Helper()
					for range 12 {
						got, _, err := router.Choose(reg, cfg.Routes, policy, "/light")
						want := halbWant
						if name != "halb" {
							want, _, _ = router.Choose(reg, cfg.Routes, baseline, "/light")
						}
						if err != nil || got != want {
							t.Fatalf("pick = %v, %v, want %v", got, err, want)
						}
					}
				}
				const probeInterval = 2 * time.Second
				synctest.Sleep(probeInterval)
				check(a) // The startup join gets full weight.
				ready.Store(false)
				synctest.Sleep(2 * probeInterval)
				check(b)
				ready.Store(true)
				synctest.Sleep(probeInterval)
				check(b) // One success does not restore eligibility.
				synctest.Sleep(probeInterval)
				if state, _, _ := checker.Status(a.Name); state != health.Recovering {
					t.Fatalf("state = %s, want recovering", state)
				}
				check(b) // The active recovery starts at zero ramp.
				synctest.Sleep(30 * time.Second)
				check(a)
			})
		})
	}
}

func TestSlowStartProxyPassive(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		if r.URL.RawQuery == "fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, strings.Split(r.URL.Path, "/")[1])
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.Path = "/"
	path := writeHALBConfig(t)
	for _, name := range []string{"halb", "rr", "wrr", "lr", "lrt", "p2c"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := parseConfig([]string{"-config", path, "-policy", name})
				if err != nil {
					t.Fatal(err)
				}
				cfg.Backends = cfg.Backends[:2]
				cfg.PassiveHealth = &router.PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: 1000, MaxEjected: 1}
				a, b := cfg.Backends[0], cfg.Backends[1]
				for _, backend := range cfg.Backends {
					backend.URL = target.JoinPath(backend.Name)
				}
				run := func(wired bool) []string {
					t.Helper()
					reg := router.NewRegistry(cfg.Backends)
					defer reg.Reserve(b.Name)()
					checker := health.NewChecker(cfg.Backends, reg, nil)
					var handler http.Handler
					if wired {
						handler = newProxyHandler(cfg, reg, checker, nil)
					} else {
						handler = router.NewProxy(cfg.Config, reg, cfg.newPolicy(reg))
					}
					get := func(path string, wantCode int) string {
						t.Helper()
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
						if rec.Code != wantCode {
							t.Fatalf("GET %s returned %d, want %d. Body: %q", path, rec.Code, wantCode, rec.Body.String())
						}
						return rec.Body.String()
					}
					setEligible := func(backend *router.Backend) {
						t.Helper()
						if err := reg.SetEligible(backend.Name, true); err != nil {
							t.Fatal(err)
						}
					}
					setEligible(a)
					get("/light?fail", http.StatusInternalServerError)
					setEligible(b)
					if got := get("/light", http.StatusOK); got != b.Name {
						t.Fatalf("before cooldown, picked %q, want %q", got, b.Name)
					}
					synctest.Sleep(time.Second)
					if got := get("/light", http.StatusOK); got != a.Name {
						t.Fatalf("probe picked %q, want %q", got, a.Name)
					}
					var trace []string
					for range 12 {
						trace = append(trace, get("/light", http.StatusOK))
					}
					synctest.Sleep(30 * time.Second)
					return append(trace, get("/light", http.StatusOK))
				}
				got := run(true)
				if name == "halb" {
					for i, backend := range got {
						want := b.Name
						if i == len(got)-1 {
							want = a.Name
						}
						if backend != want {
							t.Fatalf("post-probe pick %d = %q, want %q", i, backend, want)
						}
					}
				} else if want := run(false); !slices.Equal(got, want) {
					t.Fatalf("post-probe picks = %v, want legacy picks %v", got, want)
				}
			})
		})
	}
}
