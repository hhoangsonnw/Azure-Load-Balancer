package router

import "time"

// LRTDecay uses LRT with idle samples treated as unmeasured.
type LRTDecay struct {
	plain       *LeastResponseTime
	now         func() time.Time
	idle        time.Duration
	lastSamples map[latencyKey]time.Time // Protected by plain.mu.
}

func NewLRTDecay(registry *Registry, alpha float64, idle time.Duration) *LRTDecay {
	return &LRTDecay{
		plain:       NewLeastResponseTime(registry, alpha),
		now:         time.Now,
		idle:        idle,
		lastSamples: make(map[latencyKey]time.Time),
	}
}

func (p *LRTDecay) Pick(class Class, eligible []*Backend) (*Backend, error) {
	p.plain.mu.Lock()
	defer p.plain.mu.Unlock()

	now := p.now()
	for _, backend := range eligible {
		p.expireLocked(latencyKey{class, backend}, now)
	}
	return p.plain.pickLocked(class, eligible)
}

func (p *LRTDecay) Observe(class Class, backend *Backend, latency time.Duration) {
	p.plain.mu.Lock()
	defer p.plain.mu.Unlock()

	key := latencyKey{class, backend}
	now := p.now()
	p.expireLocked(key, now)
	sample := float64(latency)
	if old, ok := p.plain.averages[key]; ok {
		sample = p.plain.alpha*sample + (1-p.plain.alpha)*old
	}
	p.plain.averages[key] = sample
	p.lastSamples[key] = now
}

func (p *LRTDecay) expireLocked(key latencyKey, now time.Time) {
	if last, sampled := p.lastSamples[key]; sampled && now.Sub(last) > p.idle {
		delete(p.plain.averages, key)
		delete(p.lastSamples, key)
	}
}
