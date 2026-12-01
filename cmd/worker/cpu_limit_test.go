package main

import (
	"context"
	"math"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestCPULimit(t *testing.T) {
	for _, tc := range []struct {
		name, contents string
		want           float64
		wantErr        bool
	}{
		{name: "fractional", contents: "50000 100000\n", want: 0.5},
		{name: "unlimited", contents: "max 100000\n", want: 4},
		{name: "missing", want: 4},
		{name: "unreadable", wantErr: true},
		{name: "missing_period", contents: "max\n", wantErr: true},
		{name: "invalid_period", contents: "max invalid\n", wantErr: true},
		{name: "zero_period", contents: "10000 0\n", wantErr: true},
		{name: "invalid_quota", contents: "-1 100000\n", wantErr: true},
		{name: "zero_quota", contents: "0 100000\n", wantErr: true},
		{name: "capped", contents: "800000 100000\n", want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cpu.max")
			switch tc.name {
			case "unreadable":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "missing":
			default:
				if err := os.WriteFile(path, []byte(tc.contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := readCPULimit(path, 4)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("readCPULimit = (%v, %v), want %v and error=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestCPUSamplingWorkerGauges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := newMux(defaultConfig(), new(atomic.Bool), 0.5)
		const startMetric = "process_start_time_seconds "
		var previousStart string
		for _, want := range []string{"0", "2"} {
			body := request(handler, "GET", "/metrics", "", false).Body.String()
			for _, line := range []string{"worker_uptime_seconds " + want, "worker_cpu_limit_cores 0.5"} {
				if !strings.Contains(body, "\n"+line+"\n") {
					t.Errorf("/metrics is missing %q", line)
				}
			}
			_, rest, _ := strings.Cut(body, "\n"+startMetric)
			start, _, _ := strings.Cut(rest, "\n")
			if start == "" {
				t.Fatal("/metrics is missing the process start time")
			}
			if previousStart != "" && start != previousStart {
				t.Fatalf("process start time changed from %s to %s", previousStart, start)
			}
			t.Logf("at uptime %ss: %s%s", want, startMetric, start)
			previousStart = start
			time.Sleep(2 * time.Second)
		}
	})
}

func TestCPUSamplingWorkerContract(t *testing.T) {
	server := httptest.NewServer(newMux(defaultConfig(), new(atomic.Bool), 0.5))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	backends := []*router.Backend{{Name: "worker", URL: target}}
	registry := router.NewRegistry(backends)
	sampler := health.NewCPUSampler(backends, registry, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sampler.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if utilization, age, ok := registry.CPU("worker"); ok {
			if utilization < 0 || math.IsNaN(utilization) || math.IsInf(utilization, 0) || age < 0 {
				t.Fatalf("unexpected sample: utilization=%v age=%v", utilization, age)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("sampler did not publish a sample from the worker")
		case <-ticker.C:
		}
	}
}
