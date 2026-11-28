package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
)

const listenRequired = "listen address required (-listen or config listen); ports are decided in PB-06 (OQ-02)"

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
	cfg, err := parseConfig(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Addr: cfg.Listen, Handler: newMux(cfg)}
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
