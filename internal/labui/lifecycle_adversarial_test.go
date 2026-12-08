package labui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestLabUIAdversarialDeathDuringMutation(t *testing.T) {
	if root := os.Getenv("PB57_ADVERSARIAL_HELPER"); root != "" {
		s, err := New(root, 18090)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		// Keep all proxy traffic in this child process, away from the real lab.
		started, canceled := make(chan struct{}, 1), make(chan struct{}, 1)
		s.traffic.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case canceled <- struct{}{}:
			default:
			}
			return nil, r.Context().Err()
		})
		ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
		defer stop()
		if own := s.acquire(ctx); !own.Held {
			t.Fatal(own.Detail)
		}
		assertOperation(t, s, "traffic", `{"rate":200,"mix":"light"}`, 200, "updated")
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("traffic did not reach the fake proxy")
		}
		operationDone := make(chan int, 1)
		go func() { operationDone <- post(s, "worker", `{"worker":"worker1","action":"stop"}`).Code }()
		<-ctx.Done()
		closed := make(chan struct{})
		go func() { s.Close(); close(closed) }()
		select {
		case <-canceled:
			put(t, filepath.Join(os.Getenv("HOME"), "traffic-canceled"), "")
		case <-time.After(3 * time.Second):
			t.Fatal("SIGINT did not cancel in-flight traffic")
		}
		<-closed
		if status := <-operationDone; status != 200 {
			t.Fatalf("SIGINT did not drain the active mutation: status %d", status)
		}
		if got := s.traffic.read(); *got.Rate != 0 || *got.Sent != *got.Failed {
			t.Fatalf("traffic retained work after shutdown: rate=%d sent=%d failed=%d", *got.Rate, *got.Sent, *got.Failed)
		}
		return
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			f := newFakeLab(t)
			block := filepath.Join(f.home, "block")
			put(t, block, "")
			defer os.Remove(block)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLabUIAdversarialDeathDuringMutation$")
			cmd.Env = append(os.Environ(), "PB57_ADVERSARIAL_HELPER="+f.root)
			log, err := os.Create(filepath.Join(f.home, "helper-output"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			cmd.Stdout, cmd.Stderr = log, log
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				if t.Failed() {
					t.Logf("helper output: %s", read(t, log.Name()))
				}
			}()
			awaitFile(t, filepath.Join(f.home, "blocked"))
			var group int
			if _, err := fmt.Sscan(read(t, filepath.Join(f.home, "pgid")), &group); err != nil || group <= 1 || group == syscall.Getpgrp() {
				t.Fatalf("invalid fake Compose process group %d: %v", group, err)
			}
			defer func() { _ = syscall.Kill(-group, syscall.SIGKILL) }()
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if sig == syscall.SIGKILL {
				var exit *exec.ExitError
				if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != sig {
					t.Fatalf("helper did not die from SIGKILL: %v", err)
				}
				if w := post(f.server, "retry", "{}"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "lab is locked by lab UI") {
					t.Errorf("retry should be refused while the fake Compose child owns the lock: %d %s", w.Code, w.Body)
				}
			} else {
				awaitFile(t, filepath.Join(f.home, "traffic-canceled"))
			}
			if err := os.Remove(block); err != nil {
				t.Fatal(err)
			}
			if sig == syscall.SIGINT {
				if err := cmd.Wait(); err != nil {
					t.Fatalf("interrupted helper did not drain: %v", err)
				}
			}
			f.setContainer(t, "worker2", "exited", "", "", 0)
			// The old request intended to stop worker1. The engine actually reports worker2 stopped.
			deadline := time.Now().Add(3 * time.Second)
			for {
				w := post(f.server, "retry", "{}")
				if w.Code == 200 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("could not restart after the fake child finished: %d %s", w.Code, w.Body)
				}
				time.Sleep(10 * time.Millisecond)
			}
			got := f.server.current.Workers
			if got[0].Process == nil || *got[0].Process != "running" || got[1].Process == nil || *got[1].Process != "stopped" ||
				*f.server.traffic.read().Sent != 0 {
				t.Fatalf("restarted helper did not report the observed state: %+v", got)
			}
		})
	}
}

func TestLabUIAdversarialUnreadableLogsDropCachedFields(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	path := filepath.Join(f.home, dockerName("worker1")+".logs")
	put(t, path, "2026-12-08T10:00:01Z readiness fault set=true\n"+
		"2026-12-08T10:00:02Z {\"Event\":\"workload_fault_activate\"}\n")
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	got := s.current.Workers[0]
	if got.NotReadySet == nil || !*got.NotReadySet || got.FaultActive == nil || !*got.FaultActive {
		t.Fatalf("fixture did not record the active faults: %+v", got)
	}
	for _, tc := range []struct{ name, logs string }{
		{"failed docker logs", ""},
		{"unreadable timestamp on successful read", "invalid-time readiness fault set=false\ninvalid-time {\"Event\":\"workload_fault_deactivate\"}\n"},
		{"unreadable readiness event", "2026-12-08T10:00:03Z readiness fault set=\n"},
		{"unreadable workload event", "2026-12-08T10:00:03Z {\"Event\":\"workload_fault_deactivate\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.logs == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, path, tc.logs)
			}
			s.sample(t.Context())
			got := s.current.Workers[0]
			if got.NotReadySet != nil || got.FaultActive != nil {
				t.Errorf("unreadable logs published non-null current readiness or workload fault flags")
			}
		})
	}
}

func TestLabUIAdversarialTrafficChangesAndBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := localClient()
		var mu sync.Mutex
		var starts []time.Time
		hanging := false
		client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			starts = append(starts, time.Now())
			mu.Unlock()
			if hanging {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})
		traffic := newTraffic(client)
		defer traffic.close()
		traffic.set(200, "light")
		for i := range 220 {
			time.Sleep(5 * time.Millisecond)
			synctest.Wait()
			// Several updates at each tick, including the boundary from stopped to 200/s.
			traffic.set(0, "io")
			traffic.set(199, "cpu")
			traffic.set(200, [...]string{"light", "mixed"}[i%2])
		}
		traffic.set(0, "")
		synctest.Wait()
		if len(starts) != 220 {
			t.Errorf("rapid updates dispatched %d requests in 220 five-millisecond slots", len(starts))
		}
		for i := 200; i < len(starts); i++ {
			if span := starts[i].Sub(starts[i-200]); span < time.Second {
				t.Errorf("201 requests fit in %v around rate changes", span)
				break
			}
		}
		hanging = true
		starts = nil
		traffic.set(200, "io")
		time.Sleep(time.Second)
		synctest.Wait()
		if got := traffic.read(); len(starts) != maxInFlight || *got.Skipped == 0 {
			t.Errorf("hung proxy saw %d open requests and %d skips", len(starts), *got.Skipped)
		}
		traffic.set(199, "cpu")
		traffic.set(200, "light")
		time.Sleep(time.Second)
		synctest.Wait()
		if len(starts) != maxInFlight {
			t.Errorf("rate updates opened %d requests against the hung proxy, cap is %d", len(starts), maxInFlight)
		}
		traffic.close()
		if got := traffic.read(); *got.Failed != maxInFlight || *got.Rate != 0 {
			t.Errorf("shutdown rate = %d, canceled requests = %d", *got.Rate, *got.Failed)
		}
	})
}

func TestLabUIAdversarialGeneratedSettingsStayInCheckoutScratch(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	dir := filepath.Join(f.root, ".labui")
	frozen := filepath.Join(f.root, "config/frozen")
	if err := os.Symlink(frozen, dir); err != nil {
		t.Fatal(err)
	}
	assertOperation(t, s, "proxy", `{"policy":"rr","passive":false}`, 409, ".labui must be a directory")
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(frozen, "target.json")
	put(t, target, "original")
	for _, tc := range []struct{ name, operation, body, errorText string }{
		{"proxy.override.json", "proxy", `{"policy":"rr","passive":false}`, "Compose override path is occupied"},
		{"worker-slow-1.json", "fault", `{"worker":"worker1","fault":"slow","delay_ms":1}`, "worker settings path is occupied"},
	} {
		name := filepath.Join(dir, tc.name)
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
		assertOperation(t, s, tc.operation, tc.body, 409, tc.errorText)
		if link, err := os.Readlink(name); err != nil || link != target || read(t, target) != "original" {
			t.Fatalf("refused operation changed the symlink or its target: %q, %v", link, err)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	source := filepath.Join(f.root, "config/worker.json")
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(source, 0o600); err != nil {
		t.Fatal(err)
	}
	// A FIFO lets the test stop writeSettings after its directory check and before it creates a file.
	done := make(chan int, 1)
	go func() {
		done <- post(s, "fault", `{"worker":"worker1","fault":"slow","delay_ms":1}`).Code
	}()
	var input *os.File
	deadline := time.Now().Add(3 * time.Second)
	for {
		var err error
		input, err = os.OpenFile(source, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		select {
		case status := <-done:
			if status == http.StatusConflict {
				return // Refusing the FIFO before reading also prevents the write.
			}
			t.Fatalf("fault request completed with %d before reading worker settings", status)
		default:
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			// Remove the path so a late request cannot block opening the reader.
			_ = os.Remove(source)
			t.Fatalf("waiting for worker settings to read their base file: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer input.Close()
	if err := os.Rename(dir, dir+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(frozen, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := input.WriteString(`{"light_bytes":256}`); err != nil {
		t.Fatal(err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if status := <-done; status != http.StatusConflict {
		t.Errorf("fault request returned %d after .labui was replaced", status)
	}
	entries, err := os.ReadDir(frozen)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "worker-") {
			t.Errorf("fault request wrote %s inside config/frozen after .labui was replaced", entry.Name())
		}
	}
}
