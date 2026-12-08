package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

const pb56EqualRefs = `"reference_latency_ms":{"light":10,"cpu":10,"io":10}`
const pb56EqualCosts = `"cost_units":{"light":10,"cpu":10,"io":10}`

func pb56ProxyJSON(halbFields string) string {
	return `{"halb":{` + halbFields + "}," + halbAdversarialProxyFields
}

func TestHALBAblationStartupRejectsConflictingOrClassAwareConfig(t *testing.T) {
	const common = pb56EqualRefs + "," + adversarialHALBCapacity
	const valid = common + "," + pb56EqualCosts
	const ignore = `,"ignore_request_class":true`
	for _, tc := range []struct{ name, fields, diagnostic string }{
		{"all switches including aliases", valid + ignore + `,"FIXED_WEIGHTS":true,"score_all_work\u0065rs":true`, "at most one"},
		{"case-variant conflicting pair", valid + `,"IGNORE_REQUEST_CLASS":true,"FIXED_WEIGHTS":true`, "at most one"},
		{"duplicate hides conflict", valid + ignore + `,"fixed_weights":true,"fixed_weights":false`, "repeated JSON key"},
		{"case-variant duplicate hides conflict", valid + ignore + `,"fixed_weights":true,"FIXED_WEIGHTS":false`, "repeated JSON key"},
		{"escaped duplicate hides null", valid + ignore + `,"ignore_request_cla\u0073s":null`, "repeated JSON key"},
		{"switch null", valid + `,"ignore_request_class":null`, "ignore_request_class"},
		{"switch number", valid + ignore + `,"score_all_workers":1`, "score_all_workers"},
		{"switch string", valid + ignore + `,"fixed_weights":"true"`, "fixed_weights"},
		{"omitted costs", common + ignore, "requires equal cost_units"},
		{"null costs", common + `,"cost_units":null` + ignore, "cost_units"},
		{"unequal case-variant cost", common + `,"cost_units":{"light":10,"CPU":11,"io":10}` + ignore, "requires equal cost_units"},
		{"duplicate cost", common + `,"cost_units":{"light":10,"cpu":11,"CPU":10,"io":10}` + ignore, "repeated JSON key"},
		{"string cost", common + `,"cost_units":{"light":10,"cpu":"10","io":10}` + ignore, "cost_units"},
		{"null class reference", strings.Replace(valid, `"cpu":10`, `"cpu":null`, 1) + ignore, "reference_latency_ms"},
		{"unequal case-variant reference", strings.Replace(valid, `"cpu":10`, `"CPU":11`, 1) + ignore, "requires equal reference_latency_ms"},
		{"duplicate reference", strings.Replace(valid, `"cpu":10`, `"cpu":11,"CPU":10`, 1) + ignore, "repeated JSON key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "proxy.json")
			if err := os.WriteFile(path, []byte(pb56ProxyJSON(tc.fields)), 0600); err != nil {
				t.Fatal(err)
			}
			if cfg, err := parseConfig([]string{"-config", path, "-policy", "halb"}); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("HALB = %+v, error = %v, want rejection containing %q", cfg.HALB, err, tc.diagnostic)
			}
		})
	}
}

func TestHALBAblationDisabledConfigHashAgainstLegacy(t *testing.T) {
	const baseline = pb56EqualRefs + "," + adversarialHALBCapacity + "," + pb56EqualCosts
	const legacyHash = "d9be24a8d40747a8bea134d4f8966a95885433b507110c678ff91de479227891" // ef99050, keys absent.
	const explicitFalse = `,"fixed_weights":false,"ignore_request_class":false,"score_all_workers":false`
	const explicitFalseHash = "a7365085e27b6c4148624d920858dca5a79724d437acf06a5e99538b05510e99"
	root := t.TempDir()
	dir := filepath.Join(root, "config")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "proxy.compose.json")
	load := func(fields, wantHash string) router.Config {
		t.Helper()
		if err := os.WriteFile(path, []byte(pb56ProxyJSON(fields)), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := parseConfig([]string{"-config", path, "-policy", "halb"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := runrecord.ConfigHash(root)
		if err != nil {
			t.Fatal(err)
		}
		if got != wantHash {
			t.Errorf("config_hash = %s, want %s", got, wantHash)
		}
		return cfg.Config
	}
	absent := load(baseline, legacyHash)
	disabled := load(baseline+explicitFalse, explicitFalseHash)
	if !reflect.DeepEqual(disabled, absent) {
		t.Errorf("loaded router config differs between explicit false and absent ablation keys")
	}
}

func TestHALBAblationsReleaseProxyActiveWorkExactlyOnce(t *testing.T) {
	for _, mode := range []struct {
		name, fields string
		cost         [3]int
	}{
		{"control", "", [3]int{1, 4, 2}},
		{"fixed_weights", `,"fixed_weights":true`, [3]int{1, 4, 2}},
		{"ignore_request_class", `,"ignore_request_class":true,` + pb56EqualCosts, [3]int{10, 10, 10}},
		{"score_all_workers", `,"score_all_workers":true`, [3]int{1, 4, 2}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, path string
				costIndex  int
				status     int
				aborted    bool
			}{
				{"success", "/cpu", 1, http.StatusOK, false},
				{"client cancel", "/io", 2, http.StatusBadGateway, false},
				{"header timeout", "/light", 0, http.StatusBadGateway, false},
				{"forward deadline mid-body", "/cpu", 1, http.StatusOK, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					testHALBAblationProxyRelease(t, mode.fields, tc.name, tc.path, mode.cost[tc.costIndex], tc.status, tc.aborted)
				})
			}
		})
	}
}

func testHALBAblationProxyRelease(t *testing.T, fields, scenario, route string, cost, status int, aborted bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), http.ServerContextKey, &http.Server{}), 5*time.Second)
	defer cancel()
	var reg *router.Registry
	const heldUnits = 11
	var arrivals atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if n, u := reg.Active(backend), reg.ActiveUnits(backend); n != 2 || u != float64(heldUnits+cost) {
			t.Errorf("upstream %s active = %d requests, %g units, want 2 requests and %d units", backend, n, u, heldUnits+cost)
		}
		arrivals.Add(1)
		switch scenario {
		case "success":
			io.WriteString(w, "ok")
		case "client cancel":
			cancel()
			<-r.Context().Done()
		case "header timeout":
			<-r.Context().Done()
		case "forward deadline mid-body":
			w.Header().Set("Content-Length", "2")
			io.WriteString(w, "x")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			<-r.Context().Done()
		}
	}))
	defer upstream.Close()

	path := filepath.Join(t.TempDir(), "proxy.json")
	input := pb56ProxyJSON(pb56EqualRefs + "," + adversarialHALBCapacity + fields)
	input = strings.Replace(input, `{"name":"worker","url":"http://worker"}`, `{"name":"a","url":"http://worker"},{"name":"b","url":"http://worker"},{"name":"c","url":"http://worker"}`, 1)
	input = strings.ReplaceAll(input, "http://worker", "http://"+upstream.Listener.Addr().String())
	input = strings.Replace(input, `"response_header_timeout_ms":10000`, `"response_header_timeout_ms":250,"forward_deadline_ms":500`, 1)
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]string{"-config", path, "-policy", "halb"})
	if err != nil {
		t.Fatal(err)
	}
	reg = router.NewRegistry(cfg.Backends)
	for i, backend := range cfg.Backends {
		target := *backend.URL
		target.Path = "/" + backend.Name
		backend.URL = &target
		// Keep a separate reservation on every worker to catch excess releases.
		defer reg.ReserveUnits(backend.Name, heldUnits)()
		if err := reg.SetEligible(backend.Name, true); err != nil {
			t.Fatal(err)
		}
		reg.SetCPU(backend.Name, float64(i)/4, time.Now())
	}
	upstream.Start()
	h := newProxyHandler(cfg, reg, health.NewChecker(cfg.Backends, reg, nil), nil)
	res := httptest.NewRecorder()
	panicValue := func() (value any) {
		defer func() { value = recover() }()
		h.ServeHTTP(res, httptest.NewRequestWithContext(ctx, http.MethodGet, route, nil))
		return nil
	}()
	var wantPanic any
	if aborted {
		wantPanic = http.ErrAbortHandler
	}
	if res.Code != status || panicValue != wantPanic {
		t.Errorf("response = %d, panic = %v, want %d and %v", res.Code, panicValue, status, wantPanic)
	}
	if got := arrivals.Load(); got != 1 {
		t.Errorf("upstream attempts = %d, want 1", got)
	}
	for _, backend := range cfg.Backends {
		if n, u := reg.Active(backend.Name), reg.ActiveUnits(backend.Name); n != 1 || u != heldUnits {
			t.Errorf("after forwarding on %s: active = %d requests, %g units, want held reservation of 1 request and %d units", backend.Name, n, u, heldUnits)
		}
	}
}
