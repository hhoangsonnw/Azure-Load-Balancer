package router

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestSlowStartRamp(t *testing.T) {
	for _, ms := range []int{0, -1, 4000} {
		config := testHALBConfig
		config.SlowStartMS = ms
		p, backends, now := halbWithClock(config)
		a := backends[0]
		p.StartSlowStart(a)
		start := *now
		window := 30 * time.Second
		if ms > 0 {
			window = time.Duration(ms) * time.Millisecond
		}
		for _, tc := range []struct {
			elapsed time.Duration
			want    float64
		}{
			{-time.Second, 0}, {0, 0}, {window / 4, .25}, {window / 2, .5}, {window, 1},
		} {
			*now = start.Add(tc.elapsed)
			checkHALBValue(t, "ramp fraction", p.rampFraction(a, *now), tc.want)
		}
		if _, ok := p.ramps[a]; ok {
			t.Fatal("expired ramp was retained")
		}
	}
}

func TestSlowStartLaterEventWins(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	a := backends[0]
	p.StartSlowStart(a)
	start := *now
	*now = now.Add(15 * time.Second)
	p.StartSlowStart(a)
	checkHALBValue(t, "later event restarts ramp", p.rampFraction(a, *now), 0)
	*now = start
	p.StartSlowStart(a)
	checkHALBValue(t, "older event leaves later start in place", p.rampFraction(a, start.Add(30*time.Second)), .5)
}

func TestSlowStartAdmissionFrequency(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	a, b := backends[0], backends[1]
	p.registry.SetCPU(a.Name, 0, time.Now())
	p.registry.SetCPU(b.Name, 1, time.Now())
	p.StartSlowStart(a)
	start := *now
	for _, tc := range []struct {
		elapsed  time.Duration
		min, max int
	}{
		{0, 0, 0},
		{7500 * time.Millisecond, 200, 300},
		{15 * time.Second, 450, 550},
		{30 * time.Second, 1000, 1000},
	} {
		*now = start.Add(tc.elapsed)
		got := 0
		for range 1000 {
			chosen, err := p.Pick(ClassCPU, backends[:2])
			if err != nil {
				t.Fatal(err)
			}
			if chosen == a {
				got++
			}
		}
		if got < tc.min || got > tc.max {
			t.Errorf("at %s, ramping worker got %d of 1000 picks, want [%d, %d]", tc.elapsed, got, tc.min, tc.max)
		}
	}
	if p.Fallbacks() != 0 {
		t.Fatal("an admitted singleton must not count as a fallback")
	}
}

func TestSlowStartAdmissionDraws(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	a, b, c := backends[0], backends[1], backends[2]
	wantRNG := newTwoChoiceSampler(42)
	p.StartSlowStart(b)
	p.StartSlowStart(a)
	*now = now.Add(15 * time.Second)
	for range 20 {
		want := []*Backend{}
		for _, backend := range []*Backend{a, b} {
			if wantRNG.float64() < .5 {
				want = append(want, backend)
			}
		}
		want = append(want, c)
		if got := p.admit(backends); !slices.Equal(got, want) {
			t.Fatalf("admitted %v, want %v in eligible order", got, want)
		}
	}
	p.admit(backends[:1])
	p.admit(backends[2:])
	*now = now.Add(15 * time.Second)
	p.admit(backends)
	for range 20 {
		gotA, gotB := p.sampler.draw(backends)
		wantA, wantB := wantRNG.draw(backends)
		if gotA != wantA || gotB != wantB {
			t.Fatal("singleton, ineligible, or expired ramps consumed RNG draws")
		}
	}
}

func TestSlowStartEmptyAdmissions(t *testing.T) {
	p, backends, _ := halbWithClock(testHALBConfig)
	for _, b := range backends {
		p.StartSlowStart(b)
	}
	for _, eligible := range [][]*Backend{backends[:1], backends} {
		if got, err := p.Pick(ClassLight, eligible); err != nil || !slices.Contains(eligible, got) {
			t.Fatalf("picked %v, %v with all workers at zero ramp", got, err)
		}
	}
}

func TestSlowStartFallbackUsesAdmittedBackends(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	a, b, c := backends[0], backends[1], backends[2]
	defer p.registry.Reserve(b.Name)()
	defer p.registry.Reserve(c.Name)()
	p.registry.SetCPU(b.Name, 0, time.Now())
	p.StartSlowStart(a)
	for range 10 {
		if got, err := p.Pick(ClassLight, backends); err != nil || got == a {
			t.Fatalf("fallback picked excluded rejoining worker %v, %v", got, err)
		}
	}
	if got := p.Fallbacks(); got != 10 {
		t.Fatalf("fallbacks = %d, want 10", got)
	}
	*now = now.Add(15 * time.Second)
	chosen := 0
	for range 1000 {
		got, err := p.Pick(ClassLight, backends)
		if err != nil {
			t.Fatal(err)
		}
		if got == a {
			chosen++
		}
	}
	if chosen < 450 || chosen > 550 {
		t.Fatalf("fallback gave rejoining worker %d of 1000 picks, want approximately half", chosen)
	}
}

// The ramp must exist before a successful probe returns the backend to normal
// traffic, so no request can see it at full weight (AC-25, "never earlier").
func TestSlowStartPassiveCloseStartsRampBeforeClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 1, 1, 1)
		var modes []passiveMode
		f.health.onClose = func(b *Backend) { modes = append(modes, f.health.backends[b].mode) }

		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown())
		f.finish(f.take(0, passiveProbe), OutcomeBackendFailure, PassiveProbeResult, PassiveEjected)
		if len(modes) != 0 {
			t.Fatalf("failed probe started a ramp: %v", modes)
		}
		time.Sleep(f.cooldown())
		f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		if len(modes) != 1 || modes[0] != passiveHalfOpen {
			t.Fatalf("ramp start saw modes %v, want one call while half-open", modes)
		}
	})
}
