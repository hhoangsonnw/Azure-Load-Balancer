package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

type proxyConfig struct {
	router.Config
	newPolicy func(*router.Registry) router.Policy
	policy    string
	seed      uint64
}

func parseConfig(args []string) (proxyConfig, error) {
	flags := flag.NewFlagSet("proxy", flag.ContinueOnError)
	path := flags.String("config", "", "path to a JSON config file (required)")
	listen := flags.String("listen", "", "override the HTTP listen address")
	policy := flags.String("policy", "rr", "routing policy (rr, wrr, lr, lrt, p2c)")
	seed := flags.Uint64("seed", 1, "random seed for p2c")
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
	case "p2c":
		newPolicy = func(reg *router.Registry) router.Policy { return router.NewPowerOfTwoChoices(reg, *seed) }
	default:
		return proxyConfig{}, fmt.Errorf("invalid -policy %q: expected rr, wrr, lr, lrt, or p2c", *policy)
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
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			cfg.Listen = *listen
		}
	})
	if cfg.Listen == "" {
		return proxyConfig{}, errors.New("listen address required (-listen or config listen)")
	}
	return proxyConfig{Config: cfg, newPolicy: newPolicy, policy: *policy, seed: *seed}, nil
}

func main() {
	cfg, err := parseConfig(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("policy=%s seed=%d lrt_ewma_alpha=%g", cfg.policy, cfg.seed, cfg.LRTEWMAAlpha)
	registry := router.NewRegistry(cfg.Backends)
	go health.NewChecker(cfg.Backends, registry, nil).Run(context.Background())
	handler := router.NewProxy(cfg.Config, registry, cfg.newPolicy(registry))
	log.Fatal(router.NewServer(cfg.Config, handler).ListenAndServe())
}
