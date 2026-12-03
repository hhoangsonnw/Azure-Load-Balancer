package main

import (
	"bufio"
	"bytes"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPassiveEventsDiagnosticsStderr(t *testing.T) {
	proxy := filepath.Join(t.TempDir(), "proxy")
	build := exec.Command("go", "build", "-o", proxy, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build proxy: %v\n%s", err, output)
	}
	cmd := exec.Command(proxy, "-config", "../../config/proxy.compose.json", "-listen", "127.0.0.1:0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	output := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(stdout)
		output <- data
	}()
	line := make(chan string, 1)
	go func() {
		value, _ := bufio.NewReader(stderr).ReadString('\n')
		line <- value
	}()
	select {
	case got := <-line:
		if !strings.Contains(got, "policy=") {
			t.Fatalf("diagnostic line = %q, want startup policy log on stderr", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup diagnostic did not arrive on stderr")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if leaked := <-output; !bytes.Equal(leaked, nil) {
		t.Fatalf("diagnostics leaked to stdout: %q", leaked)
	}
}
