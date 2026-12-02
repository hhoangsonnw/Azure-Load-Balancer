package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
				if err == nil || !strings.Contains(err.Error(), "rr, wrr, lr, lrt, p2c, or halb") {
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

func TestHALBPolicyFlag(t *testing.T) {
	const config = "../../config/proxy.json"
	if _, err := parseConfig([]string{"-config", config, "-policy", "halb"}); err == nil ||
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
	body := strings.Replace(string(data), "{",
		`{"halb":{"reference_latency_ms":{"light":1,"cpu":2,"io":3},"capacity_units":5},`, 1)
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
