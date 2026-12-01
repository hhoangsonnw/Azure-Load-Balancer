package health

import (
	"bufio"
	"context"
	"io"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const (
	cpuInterval = 2 * time.Second
	cpuTimeout  = time.Second
	cpuMaxGap   = 6 * time.Second
)

// CPUSampler measures CPU utilization for every configured backend.
type CPUSampler struct {
	backends  []*router.Backend
	registry  *router.Registry
	transport http.RoundTripper
}

// NewCPUSampler uses the backend probe transport by default. A supplied
// transport must honor the request context, including during body reads.
func NewCPUSampler(backends []*router.Backend, registry *router.Registry, transport http.RoundTripper) *CPUSampler {
	return &CPUSampler{backends: slices.Clone(backends), registry: registry, transport: transport}
}

// Run samples backends until cancellation and waits for all workers to exit.
// Call Run at most once at a time per CPUSampler.
func (s *CPUSampler) Run(ctx context.Context) {
	transport := s.transport
	if transport == nil {
		cloned := newBackendTransport()
		defer cloned.CloseIdleConnections()
		transport = cloned
	}
	var workers sync.WaitGroup
	for _, backend := range s.backends {
		workers.Go(func() {
			s.runBackend(ctx, transport, backend)
		})
	}
	<-ctx.Done()
	workers.Wait()
}

func (s *CPUSampler) runBackend(ctx context.Context, transport http.RoundTripper, backend *router.Backend) {
	target := backend.URL.JoinPath("metrics").String()
	ticker := time.NewTicker(cpuInterval)
	defer ticker.Stop()
	var previous cpuReading
	failing := false
	for ctx.Err() == nil {
		current, ok := readCPU(ctx, transport, target)
		if ctx.Err() != nil {
			return
		}
		if failed := !ok; failed != failing {
			failing = failed
			if failing {
				log.Printf("backend %q CPU metrics read failed", backend.Name)
			} else {
				log.Printf("backend %q CPU metrics reads recovered", backend.Name)
			}
		}
		if ok {
			if !previous.received.IsZero() && current.received.Sub(previous.received) <= cpuMaxGap &&
				current.processStart == previous.processStart &&
				current.uptime > previous.uptime && current.cpu >= previous.cpu {
				utilization := (current.cpu - previous.cpu) / (current.uptime - previous.uptime) / current.limit
				if !math.IsNaN(utilization) && !math.IsInf(utilization, 0) {
					s.registry.SetCPU(backend.Name, utilization, current.received)
				}
			}
			previous = current
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type cpuReading struct {
	cpu, uptime, limit, processStart float64
	received                         time.Time
}

func readCPU(ctx context.Context, transport http.RoundTripper, target string) (cpuReading, bool) {
	ctx, cancel := context.WithTimeout(ctx, cpuTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return cpuReading{}, false
	}
	resp, err := transport.RoundTrip(req)
	if resp == nil || resp.Body == nil {
		return cpuReading{}, false
	}
	defer resp.Body.Close()
	// Reject upgrades before reading: their bodies can outlive the deadline.
	if err != nil || resp.StatusCode != http.StatusOK {
		return cpuReading{}, false
	}
	reading, ok := parseCPUMetrics(resp.Body)
	reading.received = time.Now()
	deadline, _ := ctx.Deadline()
	return reading, ok && reading.received.Before(deadline) && ctx.Err() == nil
}

func parseCPUMetrics(body io.Reader) (cpuReading, bool) {
	const (
		cpuMetric    = "process_cpu_seconds_total"
		uptimeMetric = "worker_uptime_seconds"
		limitMetric  = "worker_cpu_limit_cores"
		startMetric  = "process_start_time_seconds"
	)
	values := make(map[string]float64, 4)
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		switch name {
		case cpuMetric, uptimeMetric, limitMetric, startMetric:
			if _, duplicate := values[name]; duplicate || len(fields) != 2 {
				return cpuReading{}, false
			}
			value, err := strconv.ParseFloat(fields[1], 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				return cpuReading{}, false
			}
			values[name] = value
		}
	}
	if scanner.Err() != nil || len(values) != 4 || values[limitMetric] <= 0 {
		return cpuReading{}, false
	}
	return cpuReading{
		cpu:          values[cpuMetric],
		uptime:       values[uptimeMetric],
		limit:        values[limitMetric],
		processStart: values[startMetric],
	}, true
}
