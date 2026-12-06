package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/metrics"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

type proxyConfig struct {
	router.Config
	newPolicy func(*router.Registry) router.Policy
	policy    string
	seed      uint64

	assignmentLog bool
	events        func(router.PassiveEvent)
}

func parseConfig(args []string) (proxyConfig, error) {
	flags := flag.NewFlagSet("proxy", flag.ContinueOnError)
	path := flags.String("config", "", "path to a JSON config file (required)")
	listen := flags.String("listen", "", "override the HTTP listen address")
	policy := flags.String("policy", "rr", "routing policy (rr, wrr, lr, lrt, lrt-decay, p2c, halb)")
	seed := flags.Uint64("seed", 1, "random seed for p2c and halb")
	assignmentLog := flags.Bool("assignment-log", false, "write each request's backend and assignment time to stdout as JSON")
	if err := flags.Parse(args); err != nil {
		return proxyConfig{}, err
	}
	var newPolicy func(*router.Registry) router.Policy
	var cfg router.Config
	switch *policy {
	case "rr":
		newPolicy = func(*router.Registry) router.Policy { return new(router.RoundRobin) }
	case "wrr":
		newPolicy = func(*router.Registry) router.Policy { return new(router.SmoothWRR) }
	case "lr":
		newPolicy = func(reg *router.Registry) router.Policy { return router.NewLeastRequests(reg) }
	case "lrt":
		newPolicy = func(reg *router.Registry) router.Policy { return router.NewLeastResponseTime(reg, cfg.LRTEWMAAlpha) }
	case "lrt-decay":
		newPolicy = func(reg *router.Registry) router.Policy {
			return router.NewLRTDecay(reg, cfg.LRTEWMAAlpha, cfg.LRTDecay.IdleDuration())
		}
	case "p2c":
		newPolicy = func(reg *router.Registry) router.Policy { return router.NewPowerOfTwoChoices(reg, *seed) }
	case "halb":
		newPolicy = func(reg *router.Registry) router.Policy { return router.NewHALB(reg, *seed, *cfg.HALB) }
	default:
		return proxyConfig{}, fmt.Errorf("invalid -policy %q: expected rr, wrr, lr, lrt, lrt-decay, p2c, or halb", *policy)
	}
	if *path == "" {
		return proxyConfig{}, errors.New("-config is required")
	}

	file, err := os.Open(*path)
	if err != nil {
		return proxyConfig{}, err
	}
	defer file.Close()
	cfg, err = router.LoadConfig(file)
	if err != nil {
		return proxyConfig{}, fmt.Errorf("config %q: %w", *path, err)
	}
	if *policy == "halb" && cfg.HALB == nil {
		return proxyConfig{}, errors.New("-policy halb requires a halb config block")
	}
	if *policy == "lrt-decay" && cfg.LRTDecay == nil {
		return proxyConfig{}, errors.New("-policy lrt-decay requires an lrt_decay config block")
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			cfg.Listen = *listen
		}
	})
	if cfg.Listen == "" {
		return proxyConfig{}, errors.New("listen address required (-listen or config listen)")
	}
	if _, ok := cfg.Routes.Classify(metrics.Path); ok {
		return proxyConfig{}, fmt.Errorf("config %q: route %s is reserved for the proxy's metrics", *path, metrics.Path)
	}
	return proxyConfig{Config: cfg, newPolicy: newPolicy, policy: *policy, seed: *seed, assignmentLog: *assignmentLog}, nil
}

func newProxyHandler(cfg proxyConfig, registry *router.Registry, checker *health.Checker, assignments *slog.Logger) http.Handler {
	policy := cfg.newPolicy(registry)
	m := metrics.New(cfg.Config, checker.Status, cfg.policy, assignments)
	if counter, ok := policy.(interface{ Fallbacks() uint64 }); ok {
		m.RegisterHALBFallbacks(counter.Fallbacks)
	}
	if s, ok := policy.(router.SlowStarter); ok {
		checker.OnRecovery(s.StartSlowStart)
	}
	if cfg.events != nil {
		checker.OnEligibilityChange(func(backend *router.Backend, ready bool, changed time.Time, seq uint64) {
			cause := "probe_success"
			if !ready {
				cause = "probe_failure"
			}
			cfg.events(router.PassiveEvent{
				Kind: router.ReadinessChanged, Time: changed, Seq: seq, Cause: cause, Ready: &ready,
				Outcome: router.Outcome{Backend: backend},
			})
		})
	}
	return m.Handler(router.NewProxy(cfg.Config, registry, policy,
		router.WithAssignmentObserver(m.Assigned), router.WithPassiveEvents(cfg.events)))
}

func main() {
	started := time.Now()
	cfg, err := parseConfig(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	var logMu sync.Mutex
	stderr := proxyLogWriter{os.Stderr, &logMu}
	log.SetOutput(stderr)
	cfg.events = logPassiveEvents(log.New(stderr, "", 0), started)
	log.Printf("policy=%s seed=%d lrt_ewma_alpha=%g assignment_log=%t", cfg.policy, cfg.seed, cfg.LRTEWMAAlpha, cfg.assignmentLog)
	registry := router.NewRegistry(cfg.Backends)
	checker := health.NewChecker(cfg.Backends, registry, nil)
	var assignments *slog.Logger
	if cfg.assignmentLog {
		assignments = slog.New(slog.NewJSONHandler(proxyLogWriter{os.Stdout, &logMu}, nil))
	}
	handler := newProxyHandler(cfg, registry, checker, assignments)
	go checker.Run(context.Background())
	go health.NewCPUSampler(cfg.Backends, registry, nil).Run(context.Background())
	log.Fatal(router.NewServer(cfg.Config, handler).ListenAndServe())
}
