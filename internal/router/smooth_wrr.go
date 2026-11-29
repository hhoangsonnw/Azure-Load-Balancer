package router

import (
	"math/big"
	"sync"
)

// SmoothWRR spreads picks according to backend weights across all request classes.
// The zero value is ready to use.
type SmoothWRR struct {
	mu      sync.Mutex
	current map[*Backend]*big.Int
}

func (p *SmoothWRR) Pick(_ Class, eligible []*Backend) (*Backend, error) {
	if len(eligible) == 0 {
		return nil, ErrNoEligible
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.current == nil {
		p.current = make(map[*Backend]*big.Int, len(eligible))
	}
	// An accumulated score plus its weight can exceed int even when the total fits.
	var increment big.Int
	var total int
	var best *Backend
	var bestScore *big.Int
	for _, backend := range eligible {
		weight := max(1, backend.Weight)
		total += weight
		score := p.current[backend]
		if score == nil {
			score = new(big.Int)
			p.current[backend] = score
		}
		score.Add(score, increment.SetInt64(int64(weight)))
		if best == nil || score.Cmp(bestScore) > 0 {
			best, bestScore = backend, score
		}
	}
	bestScore.Sub(bestScore, increment.SetInt64(int64(total)))
	return best, nil
}
