package router

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
)

func sandboxNumber(v float64) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(v, 'f', 3, 64), "0"), ".")
}

func (e *SandboxHistoryItem) row(label string, backends []*Backend, cell func(*Backend) string) {
	row := SandboxRow{Label: label}
	for _, b := range backends {
		row.Cells[sandboxIndex(b)] = cell(b)
	}
	e.Rows = append(e.Rows, row)
}

func (s *sandbox) active(b *Backend) string {
	return strconv.Itoa(s.registry.Active(b.Name))
}

func (s *sandbox) average(class Class, b *Backend) (value, age string, expired bool, raw float64) {
	key := latencyKey{class, b}
	switch p := s.policy.(type) {
	case *LeastResponseTime:
		if average, measured := p.averages[key]; measured {
			return sandboxNumber(average/float64(time.Millisecond)) + " ms", "", false, average
		}
	case *LRTDecay:
		if last, measured := p.lastSamples[key]; measured {
			elapsed := s.now.Sub(last)
			age = elapsed.String()
			if elapsed > p.idle {
				return "Expired", age, true, 0
			}
			average := p.plain.averages[key]
			return sandboxNumber(average/float64(time.Millisecond)) + " ms", age, false, average
		}
	case *HALB:
		if average, measured := p.latencyEstimate(key, s.now); measured {
			return sandboxNumber(average) + " ms", "", false, average
		}
	}
	return "Unmeasured", "", false, 0
}

func (s *sandbox) samplerCopy() twoChoiceSampler {
	pcg := *s.pcg
	return twoChoiceSampler{rng: rand.New(&pcg)}
}

func (s *sandbox) pick(class Class, entry *SandboxHistoryItem) error {
	eligible := s.registry.Eligible()
	var rawAverages [3]float64
	var predicted *Backend
	var check bool
	if len(eligible) != 0 {
		switch p := s.policy.(type) {
		case *RoundRobin:
			slot := int(p.next.Load()%uint64(len(eligible))) + 1
			entry.row("Rotation position", eligible, func(b *Backend) string {
				for i, candidate := range eligible {
					if candidate == b {
						return strconv.Itoa(i + 1)
					}
				}
				return ""
			})
			entry.Notes = append(entry.Notes, fmt.Sprintf("Next rotation position is %d.", slot))
		case *SmoothWRR:
			entry.row("Weight", eligible, func(b *Backend) string { return strconv.Itoa(b.Weight) })
			entry.row("Score before", eligible, func(b *Backend) string {
				if score := p.current[b]; score != nil {
					return score.String()
				}
				return "0"
			})
			if len(p.current) != 0 && len(p.current) != len(eligible) {
				entry.Notes = append(entry.Notes, "The eligible set changed. Scores start again at zero.")
			} else if len(p.current) != 0 {
				for _, b := range eligible {
					if p.current[b] == nil {
						entry.Notes = append(entry.Notes, "The eligible set changed. Scores start again at zero.")
						break
					}
				}
			}
		case *LeastRequests:
			entry.row("In flight", eligible, s.active)
		case *LeastResponseTime, *LRTDecay:
			entry.row("Average", eligible, func(b *Backend) string {
				value, _, expired, raw := s.average(class, b)
				rawAverages[sandboxIndex(b)] = raw
				if expired {
					entry.Notes = append(entry.Notes, sandboxName(b)+" sample expired. The next successful finish measures it again.")
				}
				return value
			})
			entry.row("In flight", eligible, s.active)
			if _, decays := p.(*LRTDecay); decays {
				entry.row("Sample age", eligible, func(b *Backend) string {
					_, age, _, _ := s.average(class, b)
					return age
				})
			}
		case *PowerOfTwoChoices:
			check = true
			predicted = eligible[0]
			sampled := eligible
			if len(eligible) > 1 {
				shadow := s.samplerCopy()
				a, b := shadow.draw(eligible)
				predicted = a
				sampled = []*Backend{a, b}
				if s.registry.Active(b.Name) < s.registry.Active(a.Name) {
					predicted = b
				} else if s.registry.Active(a.Name) == s.registry.Active(b.Name) {
					entry.Notes = append(entry.Notes, "The first sampled worker wins the tie.")
				}
			}
			entry.row("In flight", sampled, s.active)
			for _, b := range sampled {
				entry.Sampled = append(entry.Sampled, b.Name)
			}
		case *HALB:
			check = true
			predicted = s.explainHALB(p, class, eligible, entry)
		}
	}

	// Registry.CPU uses the wall clock for freshness, even when the policy uses virtual time.
	if _, ok := s.policy.(*HALB); ok {
		received := time.Now()
		for _, b := range eligible {
			if cpu, ok := s.cpuReading(b); ok {
				s.registry.SetCPU(b.Name, cpu, received)
			} else {
				delete(s.registry.cpu, b.Name)
			}
		}
	}
	b, err := s.policy.Pick(class, eligible)
	if err == ErrNoEligible {
		if check {
			return fmt.Errorf("The sampled decision differs from the policy pick.")
		}
		entry.Summary = "No workers are eligible."
		return nil
	}
	if err != nil {
		return err
	}
	if check && b != predicted {
		return fmt.Errorf("The sampled decision differs from the policy pick.")
	}
	s.explainChoice(b, eligible, rawAverages, entry)
	entry.Picked = b.Name
	s.reserve(b, class)
	return nil
}

func (s *sandbox) explainChoice(b *Backend, eligible []*Backend, rawAverages [3]float64, entry *SandboxHistoryItem) {
	if entry.Summary != "" {
		return
	}
	name := sandboxName(b)
	switch p := s.policy.(type) {
	case *RoundRobin:
		entry.Summary = name + " is next in the rotation."
	case *SmoothWRR:
		entry.row("Score after", eligible, func(candidate *Backend) string { return p.current[candidate].String() })
		var totalWeight int
		for _, candidate := range eligible {
			totalWeight += max(1, candidate.Weight)
		}
		// Pick only subtracts the total weight from the winner.
		var winningScore big.Int
		winningScore.Add(p.current[b], big.NewInt(int64(totalWeight)))
		var tied []string
		for _, candidate := range eligible {
			if candidate != b && p.current[candidate].Cmp(&winningScore) == 0 {
				tied = append(tied, sandboxName(candidate))
			}
		}
		entry.Summary = name + " leads after adding each weight."
		if len(tied) != 0 {
			entry.Summary = name + " ties with " + strings.Join(tied, ", ") + " after adding each weight. " + name + " wins by worker order."
		}
		entry.Summary += " Its score then drops by the total weight."
	case *LeastRequests:
		entry.Summary = name + " has the fewest requests in flight."
		for _, candidate := range eligible {
			if candidate != b && s.active(candidate) == s.active(b) {
				entry.Notes = append(entry.Notes, name+" wins the tie in rotation order.")
				break
			}
		}
	case *LeastResponseTime, *LRTDecay:
		averages, active := entry.Rows[0].Cells, entry.Rows[1].Cells
		i := sandboxIndex(b)
		entry.Summary = name + " has the lowest measured average."
		if averages[i] == "Unmeasured" || averages[i] == "Expired" {
			entry.Summary = name + " is due for a new latency measurement."
		}
		for _, candidate := range eligible {
			j := sandboxIndex(candidate)
			if i != j && rawAverages[i] == rawAverages[j] && (averages[i] == averages[j] || (averages[i] == "Expired" && averages[j] == "Unmeasured") ||
				(averages[i] == "Unmeasured" && averages[j] == "Expired")) {
				if active[i] == active[j] {
					entry.Notes = append(entry.Notes, name+" wins the tie in class rotation order.")
					return
				}
				entry.Notes = append(entry.Notes, name+" has fewer requests in flight than "+sandboxName(candidate)+".")
			}
		}
	case *PowerOfTwoChoices:
		entry.Summary = name + " has the fewest requests in flight among the sampled workers."
		if len(eligible) == 1 {
			entry.Summary = name + " is the only eligible worker."
		}
	}
}
