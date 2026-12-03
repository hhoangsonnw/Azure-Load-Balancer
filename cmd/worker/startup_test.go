package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWorkloadFaultSignalDuringConfigStartup(t *testing.T) {
	worker := filepath.Join(t.TempDir(), "worker")
	build := exec.Command("go", "build", "-o", worker, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v\n%s", err, output)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()

	fifo := filepath.Join(t.TempDir(), "worker.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(worker, "-config", fifo)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	opened := make(chan *os.File, 1)
	go func() {
		file, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err == nil {
			opened <- file
		}
	}()
	var config *os.File
	select {
	case config = <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach config loading")
	}
	if err := cmd.Process.Signal(syscall.SIGUSR1); err != nil {
		_ = config.Close()
		t.Fatalf("send startup SIGUSR1: %v", err)
	}
	_, writeErr := io.WriteString(config, `{"listen":"`+address+`","light_bytes":256,"cpu_bytes":1024,"cpu_rounds":20000,"io_bytes":512,"io_wait_ms":20}`)
	_ = config.Close()
	if writeErr != nil {
		t.Fatalf("write startup config: %v", writeErr)
	}

	client := &http.Client{Timeout: 100 * time.Millisecond}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get("http://" + address + "/readyz")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("/readyz = %d after startup SIGUSR1, want 503", response.StatusCode)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not serve /readyz after startup SIGUSR1")
}
