package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/jsonkeys"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Config struct {
	Listen        string
	LightBytes    int
	CPUBytes      int
	CPURounds     int
	IOBytes       int
	IOWaitMS      int
	WorkloadFault faultConfig
}

func defaultConfig() Config {
	return Config{LightBytes: 256, CPUBytes: 1024, CPURounds: 20000, IOBytes: 512, IOWaitMS: 20}
}

func decodeConfig(r io.Reader, cfg *Config) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if err := jsonkeys.Check(data, false); err != nil {
		return err
	}
	// Pointers distinguish explicit nulls from omitted fields with startup defaults.
	fields := &struct {
		Listen        *string         `json:"listen"`
		LightBytes    *int            `json:"light_bytes"`
		CPUBytes      *int            `json:"cpu_bytes"`
		CPURounds     *int            `json:"cpu_rounds"`
		IOBytes       *int            `json:"io_bytes"`
		IOWaitMS      *int            `json:"io_wait_ms"`
		WorkloadFault json.RawMessage `json:"workload_fault"`
	}{&cfg.Listen, &cfg.LightBytes, &cfg.CPUBytes, &cfg.CPURounds, &cfg.IOBytes, &cfg.IOWaitMS, nil}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	var extra json.RawMessage
	if fields == nil || decoder.Decode(&extra) != io.EOF {
		return errors.New("expected a single JSON object")
	}
	if fields.Listen == nil {
		return errors.New("listen must be a string")
	}
	for _, field := range []struct {
		name    string
		value   *int
		maximum int
	}{
		{"light_bytes", fields.LightBytes, 1048576},
		{"cpu_bytes", fields.CPUBytes, 1048576},
		{"cpu_rounds", fields.CPURounds, 1000000},
		{"io_bytes", fields.IOBytes, 1048576},
		{"io_wait_ms", fields.IOWaitMS, 5000},
	} {
		if field.value == nil || *field.value <= 0 {
			return fmt.Errorf("%s must be > 0", field.name)
		}
		if *field.value > field.maximum {
			return fmt.Errorf("%s must be <= %d", field.name, field.maximum)
		}
	}
	workloadFault, err := decodeFault(fields.WorkloadFault)
	if err != nil {
		return fmt.Errorf("workload_fault: %w", err)
	}
	*cfg = Config{
		Listen:        *fields.Listen,
		LightBytes:    *fields.LightBytes,
		CPUBytes:      *fields.CPUBytes,
		CPURounds:     *fields.CPURounds,
		IOBytes:       *fields.IOBytes,
		IOWaitMS:      *fields.IOWaitMS,
		WorkloadFault: workloadFault,
	}
	return nil
}

const cpuSeed = "CloudAdapt"

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func newMux(cfg Config, fault *atomic.Bool, cpuLimit float64, faults ...*workloadFault) http.Handler {
	started := time.Now()
	mux := http.NewServeMux()
	registry := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "worker_http_requests_total",
		Help: "Total HTTP requests to worker workload routes.",
	}, []string{"path", "code"})
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "worker_http_request_duration_seconds",
		Help:    "HTTP request duration for worker workload routes in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"path"})
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), collectors.NewGoCollector(), requests, duration)
	registry.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "worker_uptime_seconds",
			Help: "Seconds since the worker handler was built.",
		}, func() float64 { return time.Since(started).Seconds() }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "worker_cpu_limit_cores",
			Help: "CPU available to the worker process in cores.",
		}, func() float64 { return cpuLimit }),
	)

	workload := func(path string, handler http.HandlerFunc) {
		if len(faults) != 0 {
			serve := handler
			handler = func(w http.ResponseWriter, r *http.Request) {
				delay, fail := faults[0].arrive()
				if fail {
					w.Header().Set("Content-Length", "0")
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if delay != 0 {
					timer := time.NewTimer(delay)
					defer timer.Stop()
					select {
					case <-r.Context().Done():
						w.Header().Set("Content-Length", "0")
						return
					case <-timer.C:
					}
				}
				serve(w, r)
			}
		}
		labels := prometheus.Labels{"path": path}
		mux.Handle("GET "+path, promhttp.InstrumentHandlerDuration(duration.MustCurryWith(labels),
			promhttp.InstrumentHandlerCounter(requests.MustCurryWith(labels), handler)))
	}
	workload("/light", func(w http.ResponseWriter, r *http.Request) {
		writeWorkload(w, make([]byte, cfg.LightBytes))
	})
	workload("/cpu", func(w http.ResponseWriter, r *http.Request) {
		digest := sha256.Sum256([]byte(cpuSeed))
		for round := 1; round < cfg.CPURounds; round++ {
			digest = sha256.Sum256(digest[:])
		}
		writeWorkload(w, bytes.Repeat(digest[:], 1+(cfg.CPUBytes-1)/len(digest))[:cfg.CPUBytes])
	})
	workload("/io", func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(time.Duration(cfg.IOWaitMS) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
		case <-timer.C:
		}
		if r.Context().Err() != nil {
			w.Header().Set("Content-Length", "0")
			return
		}
		writeWorkload(w, make([]byte, cfg.IOBytes))
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "0")
		if fault.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID.MatchString(id) {
			var random [16]byte
			rand.Read(random[:])
			id = hex.EncodeToString(random[:])
		}
		w.Header().Set("X-Request-ID", id)

		// Look up the GET route for every method and exclude path-cleaning redirects.
		lookup := *r
		lookup.Method = http.MethodGet
		_, pattern := mux.Handler(&lookup)
		if pattern != "GET "+r.URL.Path {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Content-Length", "0")
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeWorkload(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}
