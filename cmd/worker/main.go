package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
)

const listenRequired = "listen address required (-listen or config listen)"

func parseConfig(args []string) (Config, error) {
	flags := flag.NewFlagSet("worker", flag.ContinueOnError)
	path := flags.String("config", "", "path to a JSON config file")
	listen := flags.String("listen", "", "HTTP listen address")
	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}

	cfg := defaultConfig()
	if *path != "" {
		file, err := os.Open(*path)
		if err != nil {
			return Config{}, err
		}
		defer file.Close()
		if err := decodeConfig(file, &cfg); err != nil {
			return Config{}, fmt.Errorf("config %q: %w", *path, err)
		}
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			cfg.Listen = *listen
		}
	})
	if cfg.Listen == "" {
		return Config{}, errors.New(listenRequired)
	}
	return cfg, nil
}

func main() {
	log.SetFlags(0)
	signals := registerFaultSignals()
	defer signal.Stop(signals)
	cfg, err := parseConfig(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	var readyFault atomic.Bool
	fault := workloadFault{config: cfg.WorkloadFault, log: log.Default()}
	defer consumeFaultSignals(signals, &readyFault, &fault)()
	// ponytail: only the cgroup v2 root is checked. Nested limits such as systemd CPUQuota require resolving the process's cgroup.
	cpuLimit, err := readCPULimit("/sys/fs/cgroup/cpu.max", runtime.NumCPU())
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Addr: cfg.Listen, Handler: newMux(cfg, &readyFault, cpuLimit, &fault)}
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func registerFaultSignals() chan os.Signal {
	signals := make(chan os.Signal, 64)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM, syscall.SIGVTALRM)
	return signals
}

func consumeFaultSignals(signals chan os.Signal, fault *atomic.Bool, workload *workloadFault) func() {
	handle := func(sig os.Signal) {
		if sig == syscall.SIGALRM || sig == syscall.SIGVTALRM {
			if workload != nil {
				workload.set(sig == syscall.SIGALRM, time.Now())
			}
			return
		}
		set := sig == syscall.SIGUSR1
		if fault.Swap(set) != set {
			log.Printf("readiness fault set=%t", set)
		}
	}
	// Apply startup signals before serving the first request.
	for range len(signals) {
		handle(<-signals)
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for sig := range signals {
			handle(sig)
		}
	}()
	return func() {
		signal.Stop(signals)
		close(signals)
		<-stopped
	}
}
