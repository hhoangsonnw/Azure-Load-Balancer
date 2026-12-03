package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

type pb49ProxyLogGate struct {
	entered, release chan struct{}
	first            sync.Once
}

func (w *pb49ProxyLogGate) Write(data []byte) (int, error) {
	w.first.Do(func() {
		close(w.entered)
		<-w.release
	})
	return len(data), nil
}

func TestPB49AdversarialReadinessLogDoesNotBlockChecker(t *testing.T) {
	cfg, err := parseConfig([]string{"-config", "../../config/proxy.compose.json"})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backends = cfg.Backends[:1]
	backend := cfg.Backends[0]
	reg := router.NewRegistry(cfg.Backends)
	var probes atomic.Int32
	checker := health.NewChecker(cfg.Backends, reg, slowStartProbeTransport(func(*http.Request) (*http.Response, error) {
		probes.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	gate := &pb49ProxyLogGate{entered: make(chan struct{}), release: make(chan struct{})}
	cfg.events = logPassiveEvents(log.New(gate, "", 0), time.Now())
	newProxyHandler(cfg, reg, checker, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		checker.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		close(gate.release)
		<-done
	}()
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("initial readiness event never reached the writer")
	}
	if len(reg.Eligible()) != 1 {
		t.Fatal("the checker must have published readiness before writing the event")
	}
	status := make(chan health.State, 1)
	go func() {
		state, _, _ := checker.Status(backend.Name)
		status <- state
	}()
	previous := probes.Load()
	const wait = 3 * time.Second // More than one readiness probe interval.
	time.Sleep(wait)
	select {
	case <-status:
	default:
		t.Error("checker status blocked while a readiness event was writing")
	}
	if probes.Load() == previous {
		t.Errorf("no new readiness probes in %s with a blocked event writer (%d total)", wait, previous)
	}
}
