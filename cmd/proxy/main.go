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

func parseConfig(args []string) (router.Config, error) {
	flags := flag.NewFlagSet("proxy", flag.ContinueOnError)
	path := flags.String("config", "", "path to a JSON config file (required)")
	listen := flags.String("listen", "", "override the HTTP listen address")
	if err := flags.Parse(args); err != nil {
		return router.Config{}, err
	}
	if *path == "" {
		return router.Config{}, errors.New("-config is required")
	}

	file, err := os.Open(*path)
	if err != nil {
		return router.Config{}, err
	}
	defer file.Close()
	cfg, err := router.LoadConfig(file)
	if err != nil {
		return router.Config{}, fmt.Errorf("config %q: %w", *path, err)
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			cfg.Listen = *listen
		}
	})
	if cfg.Listen == "" {
		return router.Config{}, errors.New("listen address required (-listen or config listen)")
	}
	return cfg, nil
}

func main() {
	cfg, err := parseConfig(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	registry := router.NewRegistry(cfg.Backends)
	go health.NewChecker(cfg.Backends, registry, nil).Run(context.Background())
	handler := router.NewProxy(cfg, registry, new(router.RoundRobin))
	log.Fatal(router.NewServer(cfg, handler).ListenAndServe())
}
