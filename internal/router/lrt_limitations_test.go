package router

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Documents a known limitation (OQ-42). Change this expectation deliberately when the policy changes.
func TestLRTLimitationBrokenBackend(t *testing.T) {
	proxy, policy, backends := newLRTLimitationProxy(t,
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
	)
	counts := make(map[int]int)
	for range 30 {
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/light", nil))
		counts[rec.Code]++
	}
	goodAvg, goodSampled := policy.averages[latencyKey{ClassLight, backends[0]}]
	brokenAvg, brokenSampled := policy.averages[latencyKey{ClassLight, backends[1]}]
	t.Logf("responses=%v, good average=%v (sampled=%t), broken average=%v (sampled=%t)",
		counts, time.Duration(goodAvg), goodSampled, time.Duration(brokenAvg), brokenSampled)
	if counts[http.StatusOK] != 1 || counts[http.StatusInternalServerError] != 29 {
		t.Errorf("responses = %v, want 1 HTTP 200 and 29 HTTP 500", counts)
	}
	if !goodSampled || brokenSampled {
		t.Errorf("sampled good=%t, broken=%t, want good=true, broken=false", goodSampled, brokenSampled)
	}
}

// Documents a known limitation (OQ-42). Change this expectation deliberately when the policy changes.
func TestLRTLimitationStaleSuccess(t *testing.T) {
	var aRequests, bRequests atomic.Int32
	proxy, policy, backends := newLRTLimitationProxy(t,
		func(w http.ResponseWriter, _ *http.Request) {
			aRequests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		},
		func(w http.ResponseWriter, _ *http.Request) {
			bRequests.Add(1)
			w.WriteHeader(http.StatusOK)
		},
	)
	a, b := backends[0], backends[1]
	const aLatency, bLatency = 10 * time.Millisecond, 20 * time.Millisecond
	// Seed successful replies from before A started failing.
	policy.Observe(ClassLight, a, aLatency)
	policy.Observe(ClassLight, b, bLatency)
	counts := make(map[int]int)
	for range 30 {
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/light", nil))
		counts[rec.Code]++
	}
	aAvg := policy.averages[latencyKey{ClassLight, a}]
	bAvg := policy.averages[latencyKey{ClassLight, b}]
	t.Logf("responses=%v, A requests=%d average=%v, B requests=%d average=%v",
		counts, aRequests.Load(), time.Duration(aAvg), bRequests.Load(), time.Duration(bAvg))
	if counts[http.StatusInternalServerError] != 30 || aRequests.Load() != 30 || bRequests.Load() != 0 {
		t.Error("want all 30 requests routed to A and returning HTTP 500")
	}
	if aAvg != float64(aLatency) || bAvg != float64(bLatency) {
		t.Errorf("averages = %v, %v, want %v, %v", time.Duration(aAvg), time.Duration(bAvg), aLatency, bLatency)
	}
}

// Documents a known limitation (OQ-42). Change this expectation deliberately when the policy changes.
func TestLRTLimitationStarvation(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	policy := NewLeastResponseTime(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha)
	const aLatency, bStaleLatency, bImprovedLatency = 10 * time.Millisecond, 20 * time.Millisecond, time.Millisecond
	policy.Observe(ClassLight, a, aLatency)
	policy.Observe(ClassLight, b, bStaleLatency)
	latencies := map[*Backend]time.Duration{a: aLatency, b: bImprovedLatency}
	picks := make(map[*Backend]int)
	for range 30 {
		backend, err := policy.Pick(ClassLight, cfg.Backends)
		if err != nil {
			t.Fatal(err)
		}
		picks[backend]++
		policy.Observe(ClassLight, backend, latencies[backend])
	}
	aAvg := policy.averages[latencyKey{ClassLight, a}]
	bAvg := policy.averages[latencyKey{ClassLight, b}]
	t.Logf("A picks=%d average=%v, B picks=%d average=%v (true latency=%v)",
		picks[a], time.Duration(aAvg), picks[b], time.Duration(bAvg), bImprovedLatency)
	if picks[a] != 30 || picks[b] != 0 || bAvg != float64(bStaleLatency) {
		t.Errorf("want 30 picks for A, zero for B, and B's average to remain %v", bStaleLatency)
	}
}

func newLRTLimitationProxy(t *testing.T, first, second http.HandlerFunc) (http.Handler, *LeastResponseTime, []*Backend) {
	t.Helper()
	a := httptest.NewServer(first)
	t.Cleanup(a.Close)
	b := httptest.NewServer(second)
	t.Cleanup(b.Close)
	cfg := proxyTestConfig(t, a.URL, b.URL)
	registry := NewRegistry(cfg.Backends)
	for _, backend := range cfg.Backends {
		setEligible(t, registry, backend, true)
	}
	policy := NewLeastResponseTime(registry, cfg.LRTEWMAAlpha)
	return NewProxy(cfg, registry, policy), policy, cfg.Backends
}
