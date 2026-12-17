package labui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeLab struct {
	root, home string
	server     *Server
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestVerifyFDHelper(t *testing.T) {
	lock := os.Getenv("LABUI_VERIFY_FD3_LOCK")
	if lock == "" {
		return
	}
	var fdStat, pathStat syscall.Stat_t
	if err := syscall.Fstat(3, &fdStat); err != nil {
		t.Fatalf("fstat(3): %v", err)
	}
	if err := syscall.Stat(lock, &pathStat); err != nil {
		t.Fatalf("stat(%s): %v", lock, err)
	}
	if fdStat.Dev != pathStat.Dev || fdStat.Ino != pathStat.Ino {
		t.Fatalf("fd 3 (%d,%d) != %s (%d,%d)", fdStat.Dev, fdStat.Ino, lock, pathStat.Dev, pathStat.Ino)
	}
}

func newFakeLab(t *testing.T) fakeLab {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := fakeLab{root: filepath.Join(base, "lab with $dollar"), home: t.TempDir()}
	t.Setenv("HOME", f.home)
	t.Setenv("PATH", f.home+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ASSIGNMENT_LOG", "unexpected")
	t.Setenv("POLICY", "unexpected")
	for _, dir := range []string{"ui/dist/assets", "config/frozen", "deploy"} {
		if err := os.MkdirAll(filepath.Join(f.root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(f.root, "deploy/compose.yaml"), "fixture")
	put(t, filepath.Join(f.root, "ui/dist/index.html"), "<h1>Lab</h1>")
	put(t, filepath.Join(f.root, "config/worker.json"), `{"light_bytes":256}`)
	put(t, filepath.Join(f.root, "config/proxy.compose.json"), "{}")
	put(t, filepath.Join(f.root, frozenConfig("rr", true)), `{"passive_health":{"cooldown_ms":2000}}`)
	put(t, filepath.Join(f.home, "calls"), "")
	put(t, filepath.Join(f.home, "ps"), "proxy\trunning\nworker1\trunning\nworker2\trunning\nworker3\trunning\ngrafana\trunning\nprometheus\texited\n")
	for _, service := range services {
		f.setContainer(t, service, "running", "", "", 0)
		put(t, filepath.Join(f.home, dockerName(service)+".logs"), "")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.home, "docker"), fmt.Sprintf(`#!/bin/sh
set -eu
{
  printf '%%s' "$#"
  printf '|%%s' "$@"
  printf '|%%s\n' "${ASSIGNMENT_LOG-unset}"
} >> "$HOME/calls"
test "${POLICY-unset}" = unset || exit 7
case "$1" in
  ps)
    test ! -f "$HOME/unavailable"
    test ! -e /dev/fd/3
    cat "$HOME/ps" ;;
  inspect)
    test ! -e /dev/fd/3
    shift 5
    for service do cat "$HOME/$service.json"; done ;;
  logs)
    test ! -e /dev/fd/3
    cat "$HOME/$5.logs" >&2 ;;
  compose)
    LABUI_VERIFY_FD3_LOCK="$HOME/.cloudadapt/lab.lock" "%s" -test.run='^TestVerifyFDHelper$' >/dev/null
    if test -f "$HOME/block"; then
      /bin/ps -o pgid= -p $$ > "$HOME/pgid"
      touch "$HOME/blocked"
      while test -f "$HOME/block"; do sleep 0.02; done
    fi
    if test -f "$HOME/fail"; then exit 8; fi
    if test -f "$HOME/after.json" && test "${8-}" = -f && test "${10-}" = up; then
      for last do :; done
      mv "$HOME/after.json" "$HOME/cloudadapt-$last-1.json"
      if test -f "$HOME/fail-after"; then exit 8; fi
    fi ;;
  *) exit 9 ;;
esac
`, exe))
	f.server, err = New(f.root, 18090)
	if err != nil {
		t.Fatal(err)
	}
	f.server.lab.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.String() {
		case proxyURL + "/metrics":
			body = metricFixture
		case healthURLs[0], healthURLs[1], healthURLs[2]:
		default:
			return nil, fmt.Errorf("unexpected URL %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	t.Cleanup(f.server.Close)
	return f
}

func (f fakeLab) setContainer(t *testing.T, service, status, mounted, file string, quota int64) {
	t.Helper()
	c := container{ID: service, Name: "/" + dockerName(service), Project: project, Service: service, WorkingDir: filepath.Join(f.root, "deploy"), NanoCPUs: new(quota)}
	c.State.Status = status
	c.State.StartedAt = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	target := workerConfig
	if service == "proxy" {
		target = proxyConfig
		c.Cmd = []string{"-policy", "rr", "-seed", "1", "-assignment-log=true"}
	}
	if mounted == "" {
		mounted = "config/worker.json"
		if service == "proxy" {
			mounted = "config/proxy.compose.json"
		}
	}
	c.Mounts = append(c.Mounts, struct {
		Destination, Source, Type string
		RW                        bool
	}{target, filepath.Join(f.root, mounted), "bind", false})
	if file == "" {
		file = dockerName(service) + ".json"
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.home, file), string(data)+"\n")
}

func post(h *Server, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/"+path, strings.NewReader(body))
	req.Host = "localhost:18090"
	req.Header.Set("Origin", "http://localhost:18090")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func assertOperation(t *testing.T, s *Server, path, body string, status int, note string) {
	t.Helper()
	if w := post(s, path, body); w.Code != status || !strings.Contains(w.Body.String(), note) {
		t.Fatalf("%s = %d %s, want %d containing %q", path, w.Code, w.Body, status, note)
	}
}

func snapshotFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := fs.WalkDir(os.DirFS(root), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == ".labui" {
			return fs.SkipDir
		}
		if !entry.IsDir() {
			files[name] = read(t, filepath.Join(root, name))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestLabUIOps(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	before := snapshotFiles(t, f.root)
	assertOperation(t, s, "proxy", `{"policy":"rr","passive":true}`, 409, "ownership")
	if got := read(t, filepath.Join(f.home, "calls")); got != "" {
		t.Fatalf("unowned operation called Docker: %s", got)
	}
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	worker := func(action string) {
		t.Helper()
		assertOperation(t, s, "worker", `{"worker":"worker1","action":"`+action+`"}`, 200, "note")
	}
	for _, action := range []string{"stop", "start", "not_ready", "ready"} {
		worker(action)
	}
	f.setContainer(t, "worker1", "exited", "", "", 0)
	assertOperation(t, s, "capacity", `{"worker":"worker1","capacity":"full"}`, 409, "Start the worker")
	assertOperation(t, s, "fault", `{"worker":"worker1","fault":"off"}`, 409, "Start the worker")
	f.setContainer(t, "worker1", "running", "", "", 0)
	put(t, filepath.Join(f.home, dockerName("worker1")+".logs"), "2026-12-08T10:00:01Z readiness fault set=true\n")
	f.setContainer(t, "worker1", "running", ".labui/worker-slow-200.json", "after.json", 0)
	assertOperation(t, s, "fault", `{"worker":"worker1","fault":"slow","delay_ms":200}`, 200, "cleared the readiness fault")
	assertOperation(t, s, "fault", `{"worker":"worker1","fault":"slow","delay_ms":200}`, 200, "activation requested")
	assertOperation(t, s, "fault", `{"worker":"worker1","fault":"off"}`, 200, "deactivation requested")
	for _, c := range []struct {
		name, cpu string
	}{{"half", `"cpus":0.5`}, {"quarter", `"cpus":0.25`}, {"full", ""}} {
		assertOperation(t, s, "capacity", `{"worker":"worker1","capacity":"`+c.name+`"}`, 200, "Worker recreated")
		override := read(t, filepath.Join(f.root, ".labui/worker1.override.json"))
		if !strings.Contains(override, "worker-slow-200.json") || !strings.Contains(override, "$$dollar") ||
			(c.cpu != "" && !strings.Contains(override, c.cpu)) || (c.cpu == "" && strings.Contains(override, "cpus")) {
			t.Fatalf("invalid %s override: %s", c.name, override)
		}
	}
	f.setContainer(t, "worker2", "running", ".labui/worker-errors.json", "after.json", 0)
	assertOperation(t, s, "fault", `{"worker":"worker2","fault":"errors"}`, 200, "activation requested")
	if got := read(t, filepath.Join(f.root, ".labui/worker-errors.json")); got != `{"light_bytes":256,"workload_fault":{"profile":"error"}}` {
		t.Fatalf("settings = %s", got)
	}
	assertOperation(t, s, "proxy", `{"policy":"lrt-decay","passive":false}`, 200, "Proxy recreated")
	proxy := read(t, filepath.Join(f.root, ".labui/proxy.override.json"))
	if !strings.Contains(proxy, "proxy-lrt-decay-passive-off.json") ||
		!strings.Contains(proxy, `["-policy","lrt-decay","-seed","1","-assignment-log=false"]`) {
		t.Fatalf("proxy override = %s", proxy)
	}
	assertOperation(t, s, "traffic", `{"rate":0,"mix":"cpu"}`, 200, "updated")
	assertOperation(t, s, "reset", `{"confirm":true}`, 200, "worker3 recreated")
	if after := snapshotFiles(t, f.root); !reflect.DeepEqual(after, before) {
		t.Fatalf("files outside .labui changed: before=%v after=%v", before, after)
	}

	base := "compose|--env-file|/dev/null|-p|cloudadapt|-f|" + filepath.Join(f.root, "deploy/compose.yaml")
	recreate := "|up|-d|--no-deps|--no-build|--force-recreate|"
	override := "|-f|" + filepath.Join(f.root, ".labui") + "/"
	want := []string{
		base + "|stop|worker1|unset", base + "|start|worker1|unset",
		base + "|kill|-s|SIGUSR1|worker1|unset", base + "|kill|-s|SIGUSR2|worker1|unset",
		base + override + "worker1.override.json" + recreate + "worker1|unset",
		base + "|kill|-s|SIGALRM|worker1|unset", base + "|kill|-s|SIGALRM|worker1|unset",
		base + "|kill|-s|SIGVTALRM|worker1|unset",
		base + override + "worker1.override.json" + recreate + "worker1|unset",
		base + override + "worker1.override.json" + recreate + "worker1|unset",
		base + override + "worker1.override.json" + recreate + "worker1|unset",
		base + override + "worker2.override.json" + recreate + "worker2|unset",
		base + "|kill|-s|SIGALRM|worker2|unset",
		base + override + "proxy.override.json" + recreate + "proxy|unset",
	}
	for _, service := range services {
		want = append(want, base+recreate+service+"|true")
	}
	var got []string
	for _, line := range strings.Split(read(t, filepath.Join(f.home, "calls")), "\n") {
		_, argv, _ := strings.Cut(line, "|")
		if strings.HasPrefix(argv, "compose|") {
			got = append(got, argv)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Compose calls\ngot  %q\nwant %q", got, want)
	}
}

func TestLabUIStateAfterOperation(t *testing.T) {
	const applyError = "Docker compose: exit status 8"
	for _, tc := range []struct {
		name, reply, lastError string
		status                 int
	}{
		{"success", "Worker recreated.", "", http.StatusOK},
		{"partial failure", applyError, applyError, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLab(t)
			// Retry establishes the initial observation without starting the sampler.
			assertOperation(t, f.server, "retry", "{}", http.StatusOK, "confirmed")
			assertState := func(wantCapacity, wantError string) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
				req.Host = "localhost:" + f.server.hostPort
				w := httptest.NewRecorder()
				f.server.ServeHTTP(w, req)
				var got state
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
					t.Fatalf("GET /api/state = %d %s, decode error: %v", w.Code, w.Body, err)
				}
				if capacity := got.Workers[0].Capacity; capacity == nil || *capacity != wantCapacity {
					t.Fatalf("GET /api/state = %s, want worker1 capacity %q", w.Body, wantCapacity)
				}
				if !got.Ownership.Held || got.Busy != "" || got.LastError != wantError {
					t.Fatalf("GET /api/state = %s, want ownership held, idle, last error %q", w.Body, wantError)
				}
			}
			assertState("full", "")
			f.setContainer(t, "worker1", "running", "", "after.json", 500_000_000)
			if tc.lastError != "" {
				put(t, filepath.Join(f.home, "fail-after"), "")
			}
			assertOperation(t, f.server, "capacity", `{"worker":"worker1","capacity":"half"}`, tc.status, tc.reply)
			assertState("half", tc.lastError)
		})
	}
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", path, ctx.Err())
		case <-tick.C:
		}
	}
}

func TestLabUIOpsBusyAndProcessGroup(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	block := filepath.Join(f.home, "block")
	put(t, block, "")
	defer os.Remove(block)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post(s, "worker", `{"worker":"worker1","action":"stop"}`) }()
	awaitFile(t, filepath.Join(f.home, "blocked"))
	assertOperation(t, s, "reset", `{"confirm":true}`, 409, "busy")
	assertOperation(t, s, "traffic", `{"rate":0,"mix":"io"}`, 200, "updated")
	var group int
	if _, err := fmt.Sscan(read(t, filepath.Join(f.home, "pgid")), &group); err != nil || group == syscall.Getpgrp() {
		t.Fatalf("mutation is in helper process group %d: %v", group, err)
	}
	path, err := lablock.Path()
	if err != nil {
		t.Fatal(err)
	}
	if lock, err := lablock.Acquire(path, lablock.Info{Kind: "competing run"}); err == nil {
		lock.Close()
		t.Fatal("competing run acquired the lab")
	}
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("shutdown returned while the Docker mutation was still running")
	case <-time.After(30 * time.Millisecond):
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if w := <-done; w.Code != 200 {
		t.Fatalf("operation interrupted: %d %s", w.Code, w.Body)
	}
	<-closed
}

func TestLabUIGuardsNoDocker(t *testing.T) {
	f := newFakeLab(t)
	valid := httptest.NewRequest("POST", "/api/retry", bytes.NewBufferString("{}"))
	valid.Host = "localhost:18090"
	valid.Header.Set("Content-Type", "application/json")
	valid.Header.Add("Origin", "http://localhost:18090")
	valid.Header.Add("Origin", "http://other.invalid")
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, valid)
	if w.Code != 403 || read(t, filepath.Join(f.home, "calls")) != "" {
		t.Fatalf("duplicate Origin status %d or a Docker call was made", w.Code)
	}
}

func TestLabUIOpsSIGINT(t *testing.T) {
	if root := os.Getenv("PB57_SIGNAL_ROOT"); root != "" {
		s, err := New(root, 18090)
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
		defer stop()
		if own := s.acquire(ctx); !own.Held {
			t.Fatal(own.Detail)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- post(s, "worker", `{"worker":"worker1","action":"stop"}`) }()
		<-ctx.Done()
		put(t, filepath.Join(os.Getenv("HOME"), "interrupted"), "")
		s.Close()
		if w := <-done; w.Code != 200 {
			t.Fatalf("operation interrupted by SIGINT: %d %s", w.Code, w.Body)
		}
		return
	}

	f := newFakeLab(t)
	block := filepath.Join(f.home, "block")
	put(t, block, "")
	defer os.Remove(block)
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLabUIOpsSIGINT$")
	cmd.Env = append(os.Environ(), "PB57_SIGNAL_ROOT="+f.root)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	awaitFile(t, filepath.Join(f.home, "blocked"))
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	awaitFile(t, filepath.Join(f.home, "interrupted"))
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper failed: %v\n%s", err, &output)
	}
}
