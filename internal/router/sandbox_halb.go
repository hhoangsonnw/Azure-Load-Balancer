package router

import (
	"fmt"
	"maps"
	"slices"
)

func (s *sandbox) cpuReading(b *Backend) (float64, bool) {
	switch s.cpu[sandboxIndex(b)] {
	case "low":
		return .2, true
	case "high":
		return .9, true
	default:
		return 0, false
	}
}

func (s *sandbox) explainHALB(p *HALB, class Class, eligible []*Backend, entry *SandboxHistoryItem) *Backend {
	// Each replay owns its policy. Clone the mutable fields that admit and score read.
	shadow := HALB{
		registry: p.registry, config: p.config, sampler: s.samplerCopy(), now: p.now,
		latencies: maps.Clone(p.latencies), errors: maps.Clone(p.errors), ramps: maps.Clone(p.ramps),
		poolError: p.poolError, hasPoolError: p.hasPoolError, intervalEnd: p.intervalEnd,
		intervalSampled: p.intervalSampled, degraded: p.degraded, degradedStreak: p.degradedStreak,
	}
	var ramps [3]string
	allSkipped := false
	if len(eligible) > 1 {
		// admit returns the full set if everyone passes or everyone is skipped.
		// Check for the latter without advancing the shadow used for the pick.
		probe := s.samplerCopy()
		allSkipped = true
		shadow.mu.Lock()
		for _, b := range eligible {
			if fraction := shadow.rampFraction(b, s.now); fraction < 1 {
				ramps[sandboxIndex(b)] = sandboxNumber(100*fraction) + "%"
				allSkipped = allSkipped && probe.float64() >= fraction
			} else {
				allSkipped = false
			}
		}
		shadow.mu.Unlock()
	}
	admitted := shadow.admit(eligible)
	if allSkipped {
		entry.Notes = append(entry.Notes, "Slow start: No worker passed its ramp, so HALB uses all eligible workers for this pick.")
	} else {
		for _, b := range eligible {
			if ramp := ramps[sandboxIndex(b)]; ramp != "" {
				status := "admitted"
				if !slices.Contains(admitted, b) {
					status = "skipped"
				}
				entry.Notes = append(entry.Notes, fmt.Sprintf("Slow start: %s was %s at a %s ramp.", sandboxName(b), status, ramp))
			}
		}
	}
	if shadow.degraded {
		entry.Notes = append(entry.Notes, "Degraded mode is on.")
	}
	if len(admitted) == 1 {
		b := admitted[0]
		entry.Summary = sandboxName(b) + " is the only admitted worker."
		return b
	}

	a, b := shadow.sampler.draw(admitted)
	entry.Sampled = append(entry.Sampled, a.Name, b.Name)
	cpuA, okA := s.cpuReading(a)
	cpuB, okB := s.cpuReading(b)
	if !okA || !okB {
		var missing []string
		for _, candidate := range []*Backend{a, b} {
			if _, ok := s.cpuReading(candidate); !ok {
				name := sandboxName(candidate)
				missing = append(missing, name)
				entry.Notes = append(entry.Notes, name+" has no CPU reading.")
			}
		}
		fallback := LeastRequests{registry: p.registry, order: p.fallback.order, next: p.fallback.next}
		picked, _ := fallback.Pick(class, admitted)
		entry.row("In flight", admitted, s.active)
		reason := missing[0] + " was sampled but has no CPU reading"
		if len(missing) == 2 {
			reason = missing[0] + " and " + missing[1] + " were sampled but have no CPU readings"
		}
		name := sandboxName(picked)
		entry.Summary = "Fallback: " + reason +
			", so Least Requests chooses among every admitted worker, sampled or not. It picks " + name + "."
		active := s.registry.Active(picked.Name)
		for _, candidate := range admitted {
			if candidate != picked && s.registry.Active(candidate.Name) == active {
				entry.Notes = append(entry.Notes, name+" wins the tie in rotation order.")
				break
			}
		}
		return picked
	}

	w := shadow.pickWeights(class)
	totalA, totalB := shadow.scoreCandidates(class, a, b, w, cpuA, cpuB, true)
	baseA, baseB := shadow.scoreCandidates(class, a, b, w, cpuA, cpuB, false)
	picked, other := a, b
	if totalB < totalA {
		picked, other = b, a
	}
	base := [3]float64{}
	base[sandboxIndex(a)], base[sandboxIndex(b)] = baseA, baseB
	total := [3]float64{}
	total[sandboxIndex(a)], total[sandboxIndex(b)] = totalA, totalB
	pickedScore, otherScore := sandboxNumber(total[sandboxIndex(picked)]), sandboxNumber(total[sandboxIndex(other)])
	if totalA == totalB {
		entry.Summary = fmt.Sprintf("%s and %s both score %s. Lower wins. %s wins the tie as the first sampled worker.",
			sandboxName(picked), sandboxName(other), pickedScore, sandboxName(picked))
	} else {
		entry.Summary = fmt.Sprintf("%s has the lower score: %s against %s for %s. Lower wins.",
			sandboxName(picked), pickedScore, otherScore, sandboxName(other))
		if pickedScore == otherScore {
			entry.Summary += " The scores differ beyond 3 decimals."
		}
	}
	candidates := []*Backend{a, b}

	// No other operation uses the shadow. Hold its lock for the scoring helpers.
	shadow.mu.Lock()
	defer shadow.mu.Unlock()
	var estimates [3]float64
	var hasError [3]bool
	for _, candidate := range candidates {
		i := sandboxIndex(candidate)
		estimates[i], hasError[i] = shadow.errorEstimate(candidate, s.now)
		if !hasError[i] {
			w.error = 0
			entry.Notes = append(entry.Notes, "Error term omitted: "+sandboxName(candidate)+" has no recent outcome.")
		}
	}
	for _, term := range []struct {
		label  string
		weight float64
		one    halbWeights
		raw    func(*Backend) string
	}{
		{"CPU", w.cpu, halbWeights{cpu: 1}, func(candidate *Backend) string {
			cpu, _ := s.cpuReading(candidate)
			return sandboxNumber(cpu)
		}},
		{"Latency", w.latency, halbWeights{latency: 1}, func(candidate *Backend) string {
			value, _, _, _ := s.average(class, candidate)
			return value
		}},
		{"Active work", w.active, halbWeights{active: 1}, func(candidate *Backend) string {
			return sandboxNumber(s.registry.ActiveUnits(candidate.Name)) + " units"
		}},
		{"Error", w.error, halbWeights{error: 1}, func(candidate *Backend) string {
			i := sandboxIndex(candidate)
			if !hasError[i] {
				return "Unmeasured"
			}
			return sandboxNumber(estimates[i])
		}},
	} {
		entry.row(term.label+" raw", candidates, term.raw)
		entry.row(term.label+" normalized", candidates, func(candidate *Backend) string {
			i := sandboxIndex(candidate)
			if term.one.error != 0 && !hasError[i] {
				return ""
			}
			cpu, _ := s.cpuReading(candidate)
			return sandboxNumber(shadow.score(class, candidate, term.one, cpu, estimates[i], s.now))
		})
		entry.row(term.label+" weight", candidates, func(*Backend) string { return sandboxNumber(term.weight) })
		entry.row(term.label+" points", candidates, func(candidate *Backend) string {
			cpu, _ := s.cpuReading(candidate)
			one := term.one
			one.cpu *= term.weight
			one.latency *= term.weight
			one.active *= term.weight
			one.error *= term.weight
			return sandboxNumber(shadow.score(class, candidate, one, cpu, estimates[sandboxIndex(candidate)], s.now))
		})
	}
	if shadow.degraded {
		if w.error == 0 {
			entry.Notes = append(entry.Notes, "HALB leaves out the degraded multiplier because a sampled worker has no recent outcome.")
		} else {
			entry.row("Degraded multiplier", candidates, func(candidate *Backend) string {
				i := sandboxIndex(candidate)
				return sandboxNumber(total[i] / base[i])
			})
		}
	}
	entry.row("Total score", candidates, func(candidate *Backend) string {
		return sandboxNumber(total[sandboxIndex(candidate)])
	})
	return picked
}
