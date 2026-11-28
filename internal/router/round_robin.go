package router

import "sync/atomic"

// RoundRobin counts picks across all request classes.
type RoundRobin struct {
	next atomic.Uint64
}

func (p *RoundRobin) Pick(_ Class, eligible []*Backend) (*Backend, error) {
	if len(eligible) == 0 {
		return nil, ErrNoEligible
	}
	return eligible[(p.next.Add(1)-1)%uint64(len(eligible))], nil
}
