package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestPB49AdversarialBurstRearm(t *testing.T) {
	const count, requests = 1000, 1200
	var lines bytes.Buffer
	fault := workloadFault{config: faultConfig{ErrorCount: count}, log: log.New(&lines, "", 0)}
	handler := newMux(defaultConfig(), new(atomic.Bool), 1, &fault)
	for cycle := range 5 {
		fault.set(true, time.Now())
		start := make(chan struct{})
		var wg sync.WaitGroup
		var failures atomic.Int32
		for range requests {
			wg.Go(func() {
				<-start
				switch status := request(handler, http.MethodGet, "/light", "", false).Code; status {
				case http.StatusInternalServerError:
					failures.Add(1)
				case http.StatusOK:
				default:
					t.Errorf("cycle %d: unexpected status %d", cycle, status)
				}
			})
		}
		close(start)
		wg.Wait()
		fault.set(false, time.Now())
		decoder := json.NewDecoder(&lines)
		for _, want := range []string{"workload_fault_activate", "workload_fault_burst_used_up", "workload_fault_deactivate"} {
			var event faultEvent
			if err := decoder.Decode(&event); err != nil || event.Event != want {
				t.Fatalf("cycle %d: event %+v (%v), want %s", cycle, event, err, want)
			}
			if want == "workload_fault_deactivate" && (event.Received == nil || *event.Received != requests ||
				event.Failed == nil || *event.Failed != int(failures.Load()) || failures.Load() != count) {
				t.Fatalf("cycle %d: deactivate counts %+v, observed %d failures, want %d/%d", cycle, event, failures.Load(), count, requests)
			}
		}
		if err := decoder.Decode(new(faultEvent)); err != io.EOF {
			t.Fatalf("cycle %d: want end of log, got %v", cycle, err)
		}
	}
}

type pb49FaultLogGate struct {
	entered, release chan struct{}
	first            sync.Once
	lines            faultLog
}

func (w *pb49FaultLogGate) Write(data []byte) (int, error) {
	w.first.Do(func() {
		close(w.entered)
		<-w.release
	})
	return w.lines.Write(data)
}

func TestPB49AdversarialBlockedSignalLog(t *testing.T) {
	gate := &pb49FaultLogGate{entered: make(chan struct{}), release: make(chan struct{}), lines: make(faultLog, 6)}
	release := sync.OnceFunc(func() { close(gate.release) })
	var readyFault atomic.Bool
	fault := workloadFault{log: log.New(gate, "", 0)}
	stop := sync.OnceFunc(consumeFaultSignals(registerFaultSignals(), &readyFault, &fault))
	defer stop()
	defer release()

	// The independent subscriber confirms Go relayed each signal before we
	// send the next one. This exercises the worker buffer without OS coalescing.
	witness := make(chan os.Signal, 1)
	signal.Notify(witness, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM, syscall.SIGVTALRM)
	defer signal.Stop(witness)
	send := func(sig syscall.Signal) {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-witness:
			if got != sig {
				t.Fatalf("signal relay = %v, want %v", got, sig)
			}
		case <-time.After(time.Second):
			t.Fatalf("signal relay timed out for %v", sig)
		}
	}
	send(syscall.SIGALRM)
	select {
	case <-gate.entered:
	case <-time.After(time.Second):
		t.Fatal("activation never reached the log writer")
	}
	for _, sig := range []syscall.Signal{syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM, syscall.SIGALRM, syscall.SIGVTALRM} {
		send(sig)
	}
	release()
	stop()
	if fault.active || readyFault.Load() || len(gate.lines) != 4 {
		t.Fatalf("after ALRM, USR1, USR2, ALRM, ALRM, VTALRM: workload=%t readiness fault=%t workload log lines=%d, want false/false/4",
			fault.active, readyFault.Load(), len(gate.lines))
	}
}

func TestPB49AdversarialSlowdownCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := make(faultLog, 2)
		fault := workloadFault{config: faultConfig{DelayMS: 5000}, log: log.New(lines, "", 0)}
		handler := newMux(defaultConfig(), new(atomic.Bool), 1, &fault)
		fault.set(true, time.Now())
		const requests = 64
		now := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var wg sync.WaitGroup
		for range requests {
			wg.Go(func() {
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/light", nil).WithContext(ctx))
				if res.Body.Len() != 0 {
					t.Errorf("canceled slowdown wrote %d bytes", res.Body.Len())
				}
			})
		}
		synctest.Wait()
		cancel()
		wg.Wait()
		if elapsed := time.Since(now); elapsed != 0 {
			t.Fatalf("canceled waits consumed %v of fake time, want 0", elapsed)
		}
		for _, tc := range []struct {
			method, path string
			status       int
		}{
			{http.MethodGet, "/healthz", http.StatusOK},
			{http.MethodGet, "/readyz", http.StatusOK},
			{http.MethodGet, "/metrics", http.StatusOK},
			{http.MethodPost, "/light", http.StatusMethodNotAllowed},
			{http.MethodHead, "/light", http.StatusMethodNotAllowed},
		} {
			now := time.Now()
			if got := request(handler, tc.method, tc.path, "", false).Code; got != tc.status || !time.Now().Equal(now) {
				t.Errorf("%s %s returned %d after %s, want %d immediately", tc.method, tc.path, got, time.Since(now), tc.status)
			}
		}
		fault.set(false, time.Now())
		<-lines
		var event faultEvent
		if err := json.Unmarshal(<-lines, &event); err != nil || event.Received == nil || *event.Received != requests {
			t.Fatalf("non-workload requests changed slowdown counts: %+v (%v)", event, err)
		}
	})
}
