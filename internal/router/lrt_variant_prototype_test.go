package router

import (
	"strconv"
	"testing"
	"time"
)

const (
	lrtPrototypeAlpha        = 0.2
	lrtProbeInterval         = 2 * time.Second
	lrtDecayInterval         = 10 * time.Second
	lrtSimulationStep        = 10 * time.Millisecond
	lrtSimulationDuration    = 60 * time.Second
	lrtSimulationImproveAt   = 20 * time.Second
	lrtSimulationRecoverBy   = 10 * time.Second
	lrtSimulationFinalWindow = 10 * time.Second
	lrtSimulationALatency    = 10 * time.Millisecond
	lrtSimulationBSlow       = 20 * time.Millisecond
	lrtSimulationBFast       = time.Millisecond
)

type lrtPrototypePolicy interface {
	Policy
	LatencyObserver
}

// These prototypes run sequentially and reuse plain LRT for the EWMA and tie-breaks.
type lrtPrototype struct {
	plain       *LeastResponseTime
	now         func() time.Time
	lastSamples map[latencyKey]time.Time
}

func newLRTPrototype(backends []*Backend, now func() time.Time) lrtPrototype {
	return lrtPrototype{
		plain:       NewLeastResponseTime(NewRegistry(backends), lrtPrototypeAlpha),
		now:         now,
		lastSamples: make(map[latencyKey]time.Time),
	}
}

func (p *lrtPrototype) Observe(class Class, backend *Backend, latency time.Duration) {
	p.plain.Observe(class, backend, latency)
	p.lastSamples[latencyKey{class, backend}] = p.now()
}

type lrtProbePrototype struct {
	lrtPrototype
	lastProbes map[latencyKey]time.Time
}

func (p *lrtProbePrototype) Pick(class Class, eligible []*Backend) (*Backend, error) {
	now := p.now()
	var probe *Backend
	var oldest time.Time
	for _, backend := range eligible {
		key := latencyKey{class, backend}
		last, sampled := p.lastSamples[key]
		if !sampled {
			continue
		}
		if previousProbe, probed := p.lastProbes[key]; probed && previousProbe.After(last) {
			last = previousProbe
		}
		if now.Sub(last) >= lrtProbeInterval && (probe == nil || last.Before(oldest)) {
			probe, oldest = backend, last
		}
	}
	if probe != nil {
		p.lastProbes[latencyKey{class, probe}] = now
		return probe, nil
	}
	return p.plain.Pick(class, eligible)
}

type lrtDecayPrototype struct {
	lrtPrototype
}

func (p *lrtDecayPrototype) expire(key latencyKey, now time.Time) {
	if last, sampled := p.lastSamples[key]; sampled && now.Sub(last) > lrtDecayInterval {
		// Plain LRT treats a missing average as unmeasured on both pick and observe.
		delete(p.plain.averages, key)
		delete(p.lastSamples, key)
	}
}

func (p *lrtDecayPrototype) Pick(class Class, eligible []*Backend) (*Backend, error) {
	now := p.now()
	for _, backend := range eligible {
		p.expire(latencyKey{class, backend}, now)
	}
	return p.plain.Pick(class, eligible)
}

func (p *lrtDecayPrototype) Observe(class Class, backend *Backend, latency time.Duration) {
	p.expire(latencyKey{class, backend}, p.now())
	p.lrtPrototype.Observe(class, backend, latency)
}

var lrtPrototypeVariants = []struct {
	name     string
	interval time.Duration
	policy   func(lrtPrototype) lrtPrototypePolicy
}{
	{"lrt", 0, func(base lrtPrototype) lrtPrototypePolicy { return base.plain }},
	{"probe", lrtProbeInterval, func(base lrtPrototype) lrtPrototypePolicy {
		return &lrtProbePrototype{base, make(map[latencyKey]time.Time)}
	}},
	{"decay", lrtDecayInterval, func(base lrtPrototype) lrtPrototypePolicy {
		return &lrtDecayPrototype{base}
	}},
}

func TestLRTVariantPrototypeStarvation(t *testing.T) {
	for _, variant := range lrtPrototypeVariants {
		t.Run(variant.name, func(t *testing.T) {
			backends := proxyTestConfig(t, "http://worker1", "http://worker2").Backends
			slow := simulateLRTVariant(t, backends, variant.policy, lrtSimulationBSlow)
			improved := simulateLRTVariant(t, backends, variant.policy, lrtSimulationBFast)
			first := "none"
			if improved.firstBAfterChange >= 0 {
				first = strconv.FormatInt(improved.firstBAfterChange.Milliseconds(), 10)
			}
			t.Logf("variant=%s slow-run-b-requests=%d improve-run-first-b-pick-after-improve-ms=%s improve-run-b-share-last-10s=%.2f",
				variant.name, slow.bRequests, first, improved.finalBShare)

			if variant.interval == 0 {
				if improved.firstBAfterChange >= 0 {
					t.Errorf("plain LRT picked B %v after improvement, want no picks", improved.firstBAfterChange)
				}
				return
			}
			if improved.firstBAfterChange < 0 || improved.firstBAfterChange > lrtSimulationRecoverBy {
				t.Errorf("first improved B pick delay = %s ms, want 0 to %d ms", first, lrtSimulationRecoverBy.Milliseconds())
			}
			if improved.finalBShare <= 0.5 {
				t.Errorf("final B share = %.2f, want above 0.5", improved.finalBShare)
			}
			if maxSlow := int(lrtSimulationDuration/variant.interval) + 1; slow.bRequests < 1 || slow.bRequests > maxSlow {
				t.Errorf("slow-run B picks = %d, want 1 to %d", slow.bRequests, maxSlow)
			}
		})
	}
}

type lrtSimulationResult struct {
	bRequests         int
	firstBAfterChange time.Duration
	finalBShare       float64
}

func simulateLRTVariant(t *testing.T, backends []*Backend, newPolicy func(lrtPrototype) lrtPrototypePolicy, bAfterChange time.Duration) lrtSimulationResult {
	t.Helper()
	start := time.Unix(0, 0)
	now := start
	policy := newPolicy(newLRTPrototype(backends, func() time.Time { return now }))
	a, b := backends[0], backends[1]
	policy.Observe(ClassLight, a, lrtSimulationALatency)
	policy.Observe(ClassLight, b, lrtSimulationBSlow)

	result := lrtSimulationResult{firstBAfterChange: -1}
	finalBPicks := 0
	for elapsed := time.Duration(0); elapsed < lrtSimulationDuration; elapsed += lrtSimulationStep {
		now = start.Add(elapsed)
		picked, err := policy.Pick(ClassLight, backends)
		if err != nil {
			t.Fatal(err)
		}
		latency := lrtSimulationALatency
		if picked == b {
			result.bRequests++
			latency = lrtSimulationBSlow
			if elapsed >= lrtSimulationImproveAt {
				latency = bAfterChange
				if result.firstBAfterChange < 0 {
					result.firstBAfterChange = elapsed - lrtSimulationImproveAt
				}
			}
			if elapsed >= lrtSimulationDuration-lrtSimulationFinalWindow {
				finalBPicks++
			}
		}
		policy.Observe(ClassLight, picked, latency)
	}
	result.finalBShare = float64(finalBPicks) / float64(lrtSimulationFinalWindow/lrtSimulationStep)
	return result
}

func TestLRTVariantPrototypeEligibleOnly(t *testing.T) {
	for _, variant := range lrtPrototypeVariants {
		if variant.interval == 0 {
			continue
		}
		t.Run(variant.name, func(t *testing.T) {
			backends := proxyTestConfig(t, "http://worker1", "http://worker2").Backends
			a, b := backends[0], backends[1]
			now := time.Unix(0, 0)
			policy := variant.policy(newLRTPrototype(backends, func() time.Time { return now }))
			policy.Observe(ClassLight, b, lrtSimulationBSlow)
			requireLRTPick(t, policy, backends, a) // A has no sample yet.
			now = now.Add(variant.interval + lrtSimulationStep)
			policy.Observe(ClassLight, a, lrtSimulationALatency)

			requireLRTPick(t, policy, backends[:1], a)
			requireLRTPick(t, policy, backends, b)
		})
	}
}

func TestLRTVariantPrototypeRemeasurement(t *testing.T) {
	backends := proxyTestConfig(t, "http://worker1", "http://worker2").Backends
	a, b := backends[0], backends[1]
	t.Run("probe cooldown without observation", func(t *testing.T) {
		now := time.Unix(0, 0)
		policy := &lrtProbePrototype{newLRTPrototype(backends, func() time.Time { return now }), make(map[latencyKey]time.Time)}
		policy.Observe(ClassLight, b, lrtSimulationBSlow)
		now = now.Add(lrtProbeInterval)
		policy.Observe(ClassLight, a, lrtSimulationALatency)
		now = now.Add(lrtProbeInterval)

		requireLRTPick(t, policy, backends, b) // Both are due, and B has waited longer.
		requireLRTPick(t, policy, backends, a) // B produced no sample and still has a cooldown.
		now = now.Add(lrtProbeInterval)
		policy.Observe(ClassLight, a, lrtSimulationALatency)
		requireLRTPick(t, policy, backends, b)
	})
	t.Run("decay resets stale average", func(t *testing.T) {
		now := time.Unix(0, 0)
		policy := &lrtDecayPrototype{newLRTPrototype(backends, func() time.Time { return now })}
		policy.Observe(ClassLight, b, lrtSimulationBSlow)
		now = now.Add(lrtDecayInterval)
		policy.Observe(ClassLight, a, lrtSimulationALatency)

		requireLRTPick(t, policy, backends, a)
		now = now.Add(lrtSimulationStep)
		requireLRTPick(t, policy, backends, b)
		policy.Observe(ClassLight, b, lrtSimulationBFast)
		requireLRTPick(t, policy, backends, b)
	})
}

func requireLRTPick(t *testing.T, policy Policy, eligible []*Backend, want *Backend) {
	t.Helper()
	if got, err := policy.Pick(ClassLight, eligible); err != nil || got != want {
		t.Fatalf("Pick() = %v, %v, want %v", got, err, want)
	}
}
