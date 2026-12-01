package router

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestMetricAgePerBackend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry([]*Backend{{Name: "first"}, {Name: "second"}})
		check := func(name string, utilization float64, age time.Duration, ok bool) {
			t.Helper()
			got, elapsed, present := reg.CPU(name)
			if got != utilization || elapsed != age || present != ok {
				t.Fatalf("CPU(%q) = (%v, %v, %t), want (%v, %v, %t)", name, got, elapsed, present, utilization, age, ok)
			}
		}
		check("first", 0, 0, false)
		reg.SetCPU("unknown", 1, time.Now())
		check("unknown", 0, 0, false)
		reg.SetCPU("first", 0, time.Now())
		check("first", 0, 0, true)
		check("second", 0, 0, false)

		time.Sleep(2 * time.Second)
		reg.SetCPU("second", 0.5, time.Now())
		check("first", 0, 2*time.Second, true)
		check("second", 0.5, 0, true)

		time.Sleep(time.Second)
		check("first", 0, 3*time.Second, true)
		reg.SetCPU("first", 1, time.Now())
		check("first", 1, 0, true)
		check("second", 0.5, time.Second, true)
	})
}

func TestRegistryConcurrent(t *testing.T) {
	cfg, err := LoadConfig(strings.NewReader(routerConfig))
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cfg.Backends)
	if got := reg.Eligible(); len(got) != 0 {
		t.Fatalf("initial eligible = %v, want empty", got)
	}
	if err := reg.SetEligible("unknown", true); err == nil {
		t.Fatal("SetEligible accepted an unknown backend")
	}

	checkSnapshot := func(snapshot []*Backend) {
		previous := -1
		for _, backend := range snapshot {
			index := slices.Index(cfg.Backends, backend)
			if index <= previous {
				t.Errorf("unknown, repeated or out-of-order backend in %v", snapshot)
				return
			}
			previous = index
		}
	}

	const iterations = 100
	var workers sync.WaitGroup
	start := make(chan struct{})
	for range cfg.Backends {
		workers.Go(func() {
			<-start
			for i := range iterations {
				for _, backend := range cfg.Backends {
					if err := reg.SetEligible(backend.Name, i%2 == 0); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
		workers.Go(func() {
			<-start
			policy := new(recordingPolicy)
			for range iterations {
				checkSnapshot(reg.Eligible())
				b, class, err := Choose(reg, cfg.Routes, policy, "/cpu")
				if err == ErrNoEligible {
					continue
				}
				checkSnapshot(policy.eligible)
				if err != nil || class != ClassCPU || !slices.Contains(policy.eligible, b) {
					t.Errorf("Choose = %v, %q, %v with eligible %v", b, class, err, policy.eligible)
				}
			}
		})
	}
	close(start)
	workers.Wait()

	for _, backend := range cfg.Backends {
		if err := reg.SetEligible(backend.Name, true); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := reg.Eligible()
	if !slices.Equal(snapshot, cfg.Backends) {
		t.Fatalf("eligible = %v, want %v", snapshot, cfg.Backends)
	}
	snapshot[0] = nil
	if got := reg.Eligible(); !slices.Equal(got, cfg.Backends) {
		t.Errorf("eligible changed after caller modified its slice: %v", got)
	}
}

type recordingPolicy struct {
	calls     int
	class     Class
	eligible  []*Backend
	result    *Backend
	err       error
	replace   bool
	returnNil bool
}

var _ Policy = (*recordingPolicy)(nil)

func (p *recordingPolicy) Pick(class Class, eligible []*Backend) (*Backend, error) {
	p.calls++
	p.class = class
	p.eligible = eligible
	if p.replace {
		eligible[0] = p.result
	}
	if p.returnNil {
		return nil, nil
	}
	if p.result != nil || p.err != nil {
		return p.result, p.err
	}
	return eligible[0], nil
}

func TestPolicyInterface(t *testing.T) {
	cfg, err := LoadConfig(strings.NewReader(routerConfig))
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cfg.Backends)
	want := []*Backend{cfg.Backends[0], cfg.Backends[2]}
	policy := &recordingPolicy{result: want[1]}

	for _, path := range []string{"/unmapped", "/light/child", "/light?q=1"} {
		if b, _, err := Choose(reg, cfg.Routes, policy, path); b != nil || err != ErrUnmappedRoute {
			t.Errorf("Choose(%q) = %v, %v, want ErrUnmappedRoute", path, b, err)
		}
	}
	if b, class, err := Choose(reg, cfg.Routes, policy, "/light"); b != nil || class != ClassLight || err != ErrNoEligible {
		t.Errorf("Choose with empty registry = %v, %q, %v, want light and ErrNoEligible", b, class, err)
	}
	if policy.calls != 0 {
		t.Errorf("Pick called %d times on unmapped or ineligible requests", policy.calls)
	}

	for _, backend := range want {
		if err := reg.SetEligible(backend.Name, true); err != nil {
			t.Fatal(err)
		}
	}
	for i, tt := range []struct {
		path  string
		class Class
	}{
		{"/light", ClassLight},
		{"/cpu", ClassCPU},
		{"/io", ClassIO},
	} {
		b, class, err := Choose(reg, cfg.Routes, policy, tt.path)
		if err != nil || b != want[1] || class != tt.class {
			t.Errorf("Choose(%q) = %p, %q, %v, want %p, %q, nil", tt.path, b, class, err, want[1], tt.class)
		}
		if policy.calls != i+1 || policy.class != tt.class || !slices.Equal(policy.eligible, want) {
			t.Errorf("Pick calls = %d, class = %q, eligible = %v for %s", policy.calls, policy.class, policy.eligible, tt.path)
		}
	}

	foreign := *want[0]
	for _, backend := range []*Backend{cfg.Backends[1], &foreign} {
		policy.result = backend
		if b, _, err := Choose(reg, cfg.Routes, policy, "/light"); b != nil || err == nil {
			t.Errorf("Choose returned %v, %v for a backend outside its eligible slice", b, err)
		}
	}
	policy.replace = true
	if b, _, err := Choose(reg, cfg.Routes, policy, "/light"); b != nil || err == nil {
		t.Errorf("Choose returned %v, %v after Pick inserted a foreign backend", b, err)
	}
	policy.replace = false
	pickErr := errors.New("pick failed")
	policy.result, policy.err = reg.Eligible()[0], pickErr
	if b, _, err := Choose(reg, cfg.Routes, policy, "/light"); b != nil || err != pickErr {
		t.Errorf("Choose with eligible backend and Pick error = %v, %v, want nil backend and original error", b, err)
	}
	policy.result, policy.err = nil, pickErr
	before := policy.calls
	if b, _, err := Choose(reg, cfg.Routes, policy, "/light"); b != nil || err != pickErr || policy.calls != before+1 {
		t.Errorf("Choose after Pick error = %v, %v with %d Pick calls, want original error and one call", b, err, policy.calls-before)
	}
	policy.err = nil
	policy.returnNil = true
	if b, _, err := Choose(reg, cfg.Routes, policy, "/light"); b != nil || err == nil {
		t.Errorf("Choose after Pick returned (nil, nil) = %v, %v, want an error", b, err)
	}
}
