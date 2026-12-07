package router

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	halbAlpha          = 0.2
	halbErrorReference = 0.05
	halbErrorExpiry    = 10 * time.Second
	halbErrorInterval  = 5 * time.Second
	halbLatencyDecay   = 10 * time.Second
	halbCPUFreshness   = 6 * time.Second
)

// HALB compares two uniformly sampled backends by default and falls back to
// Least Requests when a candidate lacks fresh CPU data.
type HALB struct {
	registry  *Registry
	config    HALBConfig
	sampler   twoChoiceSampler
	fallback  *LeastRequests
	fallbacks atomic.Uint64
	now       func() time.Time

	mu        sync.Mutex
	latencies map[latencyKey]halbLatencySample
	errors    map[*Backend]halbErrorSample
	ramps     map[*Backend]time.Time

	poolError       float64
	hasPoolError    bool
	intervalEnd     time.Time
	intervalSampled bool
	degraded        bool
	degradedStreak  int // Above threshold while off, below threshold while on.
}

type halbLatencySample struct {
	average  float64 // Milliseconds.
	observed time.Time
}

type halbErrorSample struct {
	estimate float64
	observed time.Time
}

type halbWeights struct {
	cpu, latency, active, error float64
}

func NewHALB(registry *Registry, seed uint64, config HALBConfig) *HALB {
	if config.SlowStartMS <= 0 {
		config.SlowStartMS = defaultHALBSlowStartMS
	}
	p := &HALB{
		registry:  registry,
		config:    config,
		sampler:   newTwoChoiceSampler(seed),
		fallback:  NewLeastRequests(registry),
		now:       time.Now,
		latencies: make(map[latencyKey]halbLatencySample),
		errors:    make(map[*Backend]halbErrorSample),
		ramps:     make(map[*Backend]time.Time),
	}
	p.intervalEnd = p.now().Add(halbErrorInterval)
	return p
}

func (p *HALB) Pick(class Class, eligible []*Backend) (*Backend, error) {
	eligible = p.admit(eligible)
	if len(eligible) == 0 {
		return nil, ErrNoEligible
	}
	if p.config.ScoreAllWorkers {
		if best := p.pickAll(class, eligible); best != nil {
			return best, nil
		}
		return p.pickFallback(class, eligible)
	}
	if len(eligible) == 1 {
		return eligible[0], nil
	}
	first, second := p.sampler.draw(eligible)
	cpuA, ageA, hasCPUA := p.registry.CPU(first.Name)
	cpuB, ageB, hasCPUB := p.registry.CPU(second.Name)
	if !hasCPUA || !hasCPUB || ageA > halbCPUFreshness || ageB > halbCPUFreshness {
		return p.pickFallback(class, eligible)
	}
	// Rescaling the weights can change the score order through rounding.
	a, b := p.scoreCandidates(class, first, second, p.pickWeights(class), cpuA, cpuB, true)
	if b < a {
		return second, nil
	}
	return first, nil
}

func (p *HALB) pickFallback(class Class, eligible []*Backend) (*Backend, error) {
	p.fallbacks.Add(1)
	return p.fallback.Pick(class, eligible)
}

// pickAll returns nil if an admitted backend lacks a fresh CPU reading.
func (p *HALB) pickAll(class Class, eligible []*Backend) *Backend {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	w := p.pickWeights(class)
	useErrors := p.config.ErrorAwareness
	samples := make([]struct{ cpu, estimate float64 }, len(eligible))
	for i, backend := range eligible {
		cpu, age, ok := p.registry.CPU(backend.Name)
		if !ok || age > halbCPUFreshness {
			return nil
		}
		samples[i].cpu = cpu
		if useErrors {
			samples[i].estimate, useErrors = p.errorEstimate(backend, now)
		}
	}
	if !useErrors {
		w.error = 0
	}
	degraded := p.degraded && useErrors

	var best *Backend
	var lowest float64
	tied := 0
	for i, backend := range eligible {
		cpu, estimate := samples[i].cpu, samples[i].estimate
		score := p.score(class, backend, w, cpu, estimate, now)
		if degraded {
			score *= 1 + 2*halbErrorTerm(estimate)
		}
		if best == nil || score < lowest {
			best, lowest, tied = backend, score, 1
		} else if score == lowest {
			// Replace the current winner with probability 1/tied.
			tied++
			p.sampler.mu.Lock()
			replace := p.sampler.rng.IntN(tied) == 0
			p.sampler.mu.Unlock()
			if replace {
				best = backend
			}
		}
	}
	return best
}

// StartSlowStart restarts the admission ramp for a rejoining backend.
func (p *HALB) StartSlowStart(backend *Backend) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	if start, ok := p.ramps[backend]; !ok || now.After(start) {
		p.ramps[backend] = now
	}
}

func (p *HALB) admit(eligible []*Backend) []*Backend {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.rollErrorInterval(now)
	if len(eligible) < 2 || len(p.ramps) == 0 {
		return eligible
	}
	var admitted []*Backend
	for i, backend := range eligible {
		fraction := p.rampFraction(backend, now)
		if fraction < 1 && p.sampler.float64() >= fraction {
			if admitted == nil {
				admitted = make([]*Backend, 0, len(eligible))
				admitted = append(admitted, eligible[:i]...)
			}
			continue
		}
		if admitted != nil {
			admitted = append(admitted, backend)
		}
	}
	if len(admitted) == 0 {
		return eligible
	}
	return admitted
}

// rampFraction requires p.mu to be held.
func (p *HALB) rampFraction(backend *Backend, now time.Time) float64 {
	start, ok := p.ramps[backend]
	if !ok {
		return 1
	}
	elapsed := now.Sub(start)
	if elapsed.Milliseconds() >= int64(p.config.SlowStartMS) {
		delete(p.ramps, backend)
		return 1
	}
	elapsedMS := float64(elapsed) / float64(time.Millisecond)
	return halbCap(elapsedMS / float64(p.config.SlowStartMS))
}

// Fallbacks returns the number of choices delegated to Least Requests.
func (p *HALB) Fallbacks() uint64 { return p.fallbacks.Load() }

func (p *HALB) Observe(class Class, backend *Backend, latency time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := latencyKey{p.latencyClass(class), backend}
	now := p.now()
	sample := float64(latency) / float64(time.Millisecond)
	if old, ok := p.latencyEstimate(key, now); ok {
		sample = halbEWMA(sample, old)
	}
	p.latencies[key] = halbLatencySample{sample, now}
}

func (p *HALB) latencyClass(class Class) Class {
	if p.config.IgnoreRequestClass {
		return ClassLight
	}
	return class
}

func (p *HALB) ObserveOutcome(outcome Outcome) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.rollErrorInterval(now)
	var sample float64
	switch outcome.Kind {
	case OutcomeSuccess:
		sample = 0
	case OutcomeBackendFailure:
		sample = 1
	default:
		return
	}
	if p.hasPoolError {
		p.poolError = halbEWMA(sample, p.poolError)
	} else {
		p.poolError, p.hasPoolError = sample, true
	}
	p.intervalSampled = true

	if old, ok := p.errorEstimate(outcome.Backend, now); ok {
		sample = halbEWMA(sample, old)
	}
	p.errors[outcome.Backend] = halbErrorSample{sample, now}
}

// rollErrorInterval requires p.mu to be held.
func (p *HALB) rollErrorInterval(now time.Time) {
	if now.Before(p.intervalEnd) {
		return
	}
	// Only the first completed interval can have a sample. Skip any empty
	// intervals while keeping the next boundary anchored to creation time.
	p.intervalEnd = now.Add(halbErrorInterval - now.Sub(p.intervalEnd)%halbErrorInterval)
	if !p.intervalSampled {
		return
	}
	p.intervalSampled = false
	if !p.config.ErrorAwareness {
		return
	}
	if p.degraded {
		if p.poolError < 0.02 {
			p.degradedStreak++
		} else {
			p.degradedStreak = 0
		}
		if p.degradedStreak == 3 {
			p.degraded, p.degradedStreak = false, 0
		}
	} else {
		if p.poolError > halbErrorReference {
			p.degradedStreak++
		} else {
			p.degradedStreak = 0
		}
		if p.degradedStreak == 2 {
			p.degraded, p.degradedStreak = true, 0
		}
	}
}

func (p *HALB) degradedMode() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.degraded
}

func halbEWMA(sample, old float64) float64 {
	return halbAlpha*sample + (1-halbAlpha)*old
}

// latencyEstimate requires p.mu to be held.
func (p *HALB) latencyEstimate(key latencyKey, now time.Time) (float64, bool) {
	sample, ok := p.latencies[key]
	if ok {
		steps := int(now.Sub(sample.observed) / halbLatencyDecay)
		if steps > 0 {
			ref := p.config.ReferenceLatencyMS.forClass(key.class)
			return ref + math.Ldexp(sample.average-ref, -steps), true
		}
	}
	return sample.average, ok
}

// errorEstimate requires p.mu to be held.
func (p *HALB) errorEstimate(backend *Backend, now time.Time) (float64, bool) {
	sample, ok := p.errors[backend]
	if !ok || now.Sub(sample.observed) >= halbErrorExpiry {
		return 0, false
	}
	return sample.estimate, true
}

func halbClassWeights(class Class) halbWeights {
	switch class {
	case ClassCPU:
		return halbWeights{cpu: .55, latency: .15, active: .20, error: .10}
	case ClassIO:
		return halbWeights{cpu: .10, latency: .45, active: .30, error: .15}
	default:
		return halbWeights{cpu: .20, latency: .40, active: .25, error: .15}
	}
}

func (p *HALB) pickWeights(class Class) halbWeights {
	if p.config.FixedWeights || p.config.IgnoreRequestClass {
		w := halbWeights{cpu: 0.85 / 3, latency: 1.0 / 3, active: 0.25}
		if p.config.ErrorAwareness {
			w.error = 0.40 / 3
		}
		return w
	}
	return halbClassWeights(class)
}

func (p *HALB) weights(class Class) halbWeights {
	w := p.pickWeights(class)
	if !p.config.ErrorAwareness && w.error != 0 {
		remaining := 1 - w.error
		w = halbWeights{cpu: w.cpu / remaining, latency: w.latency / remaining, active: w.active / remaining}
	}
	return w
}

func (p *HALB) scorePairWith(class Class, a, b *Backend, w halbWeights, cpuA, cpuB float64) (float64, float64) {
	return p.scoreCandidates(class, a, b, w, cpuA, cpuB, false)
}

func (p *HALB) scoreCandidates(class Class, a, b *Backend, w halbWeights, cpuA, cpuB float64, applyDegraded bool) (float64, float64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	errA, hasErrA := p.errorEstimate(a, now)
	errB, hasErrB := p.errorEstimate(b, now)
	if !p.config.ErrorAwareness || !hasErrA || !hasErrB {
		w.error = 0
	}
	scoreA := p.score(class, a, w, cpuA, errA, now)
	scoreB := p.score(class, b, w, cpuB, errB, now)
	if applyDegraded && p.degraded && w.error != 0 {
		scoreA *= 1 + 2*halbErrorTerm(errA)
		scoreB *= 1 + 2*halbErrorTerm(errB)
	}
	return scoreA, scoreB
}

// score uses the weights shared by all candidates while p.mu is held.
func (p *HALB) score(class Class, backend *Backend, w halbWeights, cpu, estimate float64, now time.Time) float64 {
	class = p.latencyClass(class)
	latency := 0.5
	if sample, ok := p.latencyEstimate(latencyKey{class, backend}, now); ok {
		latency = halbFraction(sample / p.config.ReferenceLatencyMS.forClass(class))
	}
	active := p.registry.ActiveUnits(backend.Name) / float64(p.config.CapacityUnits)
	return w.cpu*halbCap(cpu) + w.latency*latency + w.active*halbFraction(active) +
		w.error*halbErrorTerm(estimate)
}

func halbErrorTerm(estimate float64) float64 {
	return halbFraction(estimate / halbErrorReference)
}

func halbFraction(value float64) float64 {
	if !(value > 0) {
		return 0
	}
	if math.IsInf(value, 1) {
		return halbCap(value)
	}
	return halbCap(value / (1 + value))
}

func halbCap(value float64) float64 {
	if !(value > 0) { // Includes NaN.
		return 0
	}
	return min(value, math.Nextafter(1, 0))
}
