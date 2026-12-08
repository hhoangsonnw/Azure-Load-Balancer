package labui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

const (
	project      = "cloudadapt"
	maxDelay     = 5000
	proxyConfig  = "/config/proxy.json"
	workerConfig = "/config/worker.json"

	composeProject = "com.docker.compose.project"
	composeService = "com.docker.compose.service"
	composeDir     = "com.docker.compose.project.working_dir"
)

var (
	workers    = [...]string{"worker1", "worker2", "worker3"}
	services   = [...]string{"proxy", "worker1", "worker2", "worker3"}
	policies   = []string{"rr", "wrr", "lr", "lrt", "lrt-decay", "p2c", "halb"}
	healthURLs = [...]string{
		"http://127.0.0.1:18081/healthz", "http://127.0.0.1:18082/healthz", "http://127.0.0.1:18083/healthz",
	}
)

type ownership struct {
	Held    bool   `json:"held"`
	Problem string `json:"problem"`
	Detail  string `json:"detail"`
}

type lab struct {
	root, docker string
	env          []string
	lock         *os.File
	client       *http.Client
}

func newLab(root string) lab {
	docker, err := exec.LookPath("docker")
	if err == nil {
		docker, err = filepath.Abs(docker)
	}
	if err != nil {
		docker = ""
	}
	l := lab{root: root, docker: docker, env: []string{}, client: localClient()}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG"} {
		if value, ok := os.LookupEnv(key); ok {
			l.env = append(l.env, key+"="+value)
		}
	}
	return l
}

func (l *lab) acquire() ownership {
	path, err := lablock.Path()
	if err == nil {
		l.lock, err = lablock.Acquire(path, lablock.Info{
			Kind: "lab UI", PID: os.Getpid(), Checkout: l.root, Started: time.Now().UTC(),
		})
	}
	if err != nil {
		return ownership{Problem: "conflict", Detail: err.Error()}
	}
	return ownership{Held: true}
}

func (l *lab) release() {
	if l.lock != nil {
		_ = l.lock.Close()
		l.lock = nil
	}
	l.client.CloseIdleConnections()
}

type container struct {
	ID, Name, Project, Service, WorkingDir string
	State                                  struct {
		Status    string
		StartedAt time.Time
	}
	Cmd      []string
	NanoCPUs *int64
	Mounts   []struct {
		Destination, Source, Type string
		RW                        bool
	}
}

func (c container) process() *string {
	switch c.State.Status {
	case "running", "restarting":
		return new(c.State.Status)
	case "created", "exited", "dead":
		return new("stopped")
	case "":
		return nil
	default:
		return new("unknown")
	}
}

func (c container) mounted(destination string) string {
	for _, mount := range c.Mounts {
		if mount.Destination == destination && mount.Type == "bind" && !mount.RW {
			return mount.Source
		}
	}
	return ""
}

func dockerName(service string) string {
	return project + "-" + service + "-1"
}

// Ask for the fields the helper reads. In particular, this omits container environment variables.
const inspectFormat = `{"ID":{{json .ID}},"Name":{{json .Name}},"Project":{{json (index .Config.Labels "` + composeProject +
	`")}},"Service":{{json (index .Config.Labels "` + composeService + `")}},"WorkingDir":{{json (index .Config.Labels "` + composeDir +
	`")}},"State":{"Status":{{json .State.Status}},"StartedAt":{{json .State.StartedAt}}},"Cmd":{{json .Config.Cmd}},"NanoCPUs":{{json .HostConfig.NanoCPUs}},"Mounts":{{json .Mounts}}}`

func (l *lab) inspect(ctx context.Context) (map[string]container, monitoring, ownership) {
	unavailable := ownership{Problem: "docker_unavailable", Detail: "Could not read Docker. Check Docker and try again."}
	missing := ownership{Problem: "lab_not_running", Detail: "Start the lab with make lab, then try again."}
	list, err := l.dockerCommand(ctx, false, false, "ps", "--all", "--filter", "label="+composeProject+"="+project,
		"--format", `{{.Label "`+composeService+`"}}{{printf "\t"}}{{.State}}`)
	if err != nil {
		return nil, monitoring{}, unavailable
	}
	present := make(map[string]string)
	for line := range strings.Lines(string(list)) {
		service, status, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || service == "" || status == "" {
			return nil, monitoring{}, unavailable
		}
		if service == "k6" {
			return nil, monitoring{}, ownership{Problem: "conflict", Detail: "A k6 container is present in the lab. Remove it before trying again."}
		}
		if present[service] != "running" {
			present[service] = status
		}
	}
	args := []string{"inspect", "--type", "container", "--format", inspectFormat}
	for _, service := range services {
		if present[service] == "" {
			return nil, monitoring{}, missing
		}
		args = append(args, dockerName(service))
	}
	data, err := l.dockerCommand(ctx, false, false, args...)
	if err != nil {
		return nil, monitoring{}, unavailable
	}
	lines := json.NewDecoder(bytes.NewReader(data))
	containers := make(map[string]container, len(services))
	for _, service := range services {
		var c container
		if lines.Decode(&c) != nil || c.ID == "" || c.Name != "/"+dockerName(service) {
			return nil, monitoring{}, unavailable
		}
		if c.Project != project || c.Service != service || c.WorkingDir != filepath.Join(l.root, "deploy") {
			return nil, monitoring{}, ownership{Problem: "other_checkout", Detail: "The lab containers belong to a different checkout. Stop that lab before starting this one."}
		}
		containers[service] = c
	}
	return containers, monitoring{Grafana: new(present["grafana"] == "running"), Prometheus: new(present["prometheus"] == "running")}, ownership{Held: true}
}

func (l *lab) dockerCommand(ctx context.Context, reset, logs bool, args ...string) ([]byte, error) {
	var output bytes.Buffer
	var stdout, stderr io.Writer
	if logs {
		stderr = &output
	} else if args[0] != "compose" {
		stdout = &output
	}
	if err := l.runDocker(ctx, reset, stdout, stderr, args...); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func (l *lab) runDocker(ctx context.Context, reset bool, stdout, stderr io.Writer, args ...string) error {
	if l.docker == "" {
		return errors.New("Docker executable was unavailable at startup.")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.docker, args...)
	cmd.Dir, cmd.Env = l.root, slices.Clone(l.env)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = sampleInterval
	if args[0] == "compose" {
		if reset {
			cmd.Env = append(cmd.Env, "ASSIGNMENT_LOG=true")
		}
		cmd.ExtraFiles = []*os.File{l.lock}
	}
	if args[0] == "compose" || args[0] == "logs" {
		// Cancel the entire invocation, including any child holding an output pipe.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("Docker %s: %w", args[0], ctx.Err())
		}
		return fmt.Errorf("Docker %s: %w", args[0], err)
	}
	return nil
}

func (l *lab) compose(ctx context.Context, override string, reset bool, args ...string) error {
	base := []string{"compose", "--env-file", "/dev/null", "-p", project, "-f", filepath.Join(l.root, "deploy", "compose.yaml")}
	if override != "" {
		base = append(base, "-f", override)
	}
	_, err := l.dockerCommand(ctx, reset, false, append(base, args...)...)
	return err
}

func (l *lab) recreate(ctx context.Context, service, override string, reset bool) error {
	return l.compose(ctx, override, reset, "up", "-d", "--no-deps", "--no-build", "--force-recreate", service)
}

func (l *lab) signal(ctx context.Context, service, signal string) error {
	return l.compose(ctx, "", false, "kill", "-s", signal, service)
}

type settings struct {
	mode  string
	delay int
}

func settingsFile(s settings) string {
	switch s.mode {
	case "none":
		return "config/worker.json"
	case "errors":
		return ".labui/worker-errors.json"
	case "slow":
		return ".labui/worker-slow-" + strconv.Itoa(s.delay) + ".json"
	}
	return ""
}

func (l *lab) workerSettings(c container) settings {
	source := c.mounted(workerConfig)
	if source == filepath.Join(l.root, "config/worker.json") {
		return settings{mode: "none"}
	}
	dir := filepath.Join(l.root, ".labui")
	if filepath.Dir(source) != dir {
		return settings{}
	}
	name := filepath.Base(source)
	if name == "worker-errors.json" {
		return settings{mode: "errors"}
	}
	delay, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "worker-slow-"), ".json"))
	if err == nil && delay >= 1 && delay <= maxDelay && source == filepath.Join(l.root, settingsFile(settings{"slow", delay})) {
		return settings{"slow", delay}
	}
	return settings{}
}

func (l *lab) directory() (*os.Root, error) {
	path := filepath.Join(l.root, ".labui")
	if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New(".labui must be a directory in this checkout")
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(opened, info) {
		dir.Close()
		return nil, errors.New(".labui changed while opening generated settings")
	}
	return dir, nil
}

func checkDirectory(dir *os.Root) error {
	info, err := os.Lstat(dir.Name())
	opened, statErr := dir.Stat(".")
	if err != nil || statErr != nil || !os.SameFile(info, opened) {
		return errors.New(".labui changed while generating settings")
	}
	return nil
}

func (l *lab) writeSettings(s settings) (string, error) {
	path := filepath.Join(l.root, settingsFile(s))
	if s.mode == "none" {
		return path, nil
	}
	if s.mode != "errors" && s.mode != "slow" {
		return "", errors.New("The mounted worker settings are unknown.")
	}
	dir, err := l.directory()
	if err != nil {
		return "", err
	}
	defer dir.Close()
	base, err := os.ReadFile(filepath.Join(l.root, "config/worker.json"))
	if err != nil {
		return "", err
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(base, &cfg); err != nil {
		return "", err
	}
	fault := json.RawMessage(`{"profile":"error"}`)
	if s.mode == "slow" {
		fault = fmt.Appendf(nil, `{"profile":"slowdown","delay_ms":%d}`, s.delay)
	}
	cfg["workload_fault"] = fault
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	if err := checkDirectory(dir); err != nil {
		return "", err
	}
	name := filepath.Base(path)
	if info, err := dir.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return "", errors.New("The worker settings path is occupied.")
		}
		existing, err := dir.ReadFile(name)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(existing, data) {
			return "", errors.New("The worker settings file has unexpected content.")
		}
		return path, checkDirectory(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	// Publish fully written settings without replacing an existing file.
	tmp, err := writeTemp(dir, data)
	if err != nil {
		return "", err
	}
	defer dir.Remove(tmp)
	if err := dir.Link(tmp, name); err != nil {
		return "", err
	}
	return path, checkDirectory(dir)
}

func writeTemp(dir *os.Root, data []byte) (string, error) {
	name := "write-" + rand.Text() + ".json"
	tmp, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, writeErr := tmp.Write(data)
	modeErr := tmp.Chmod(0o644)
	if err := errors.Join(writeErr, modeErr, tmp.Close()); err != nil {
		_ = dir.Remove(name)
		return "", err
	}
	return name, nil
}

type overrideService struct {
	Command []string    `json:"command,omitempty"`
	CPUs    float64     `json:"cpus,omitempty"`
	Volumes []bindMount `json:"volumes"`
}

type bindMount struct {
	Type     string          `json:"type"`
	Source   string          `json:"source"`
	Target   string          `json:"target"`
	ReadOnly bool            `json:"read_only"`
	Bind     json.RawMessage `json:"bind"`
}

func (l *lab) writeOverride(service, source, target string, option overrideService) (string, error) {
	dir, err := l.directory()
	if err != nil {
		return "", err
	}
	defer dir.Close()
	name := service + ".override.json"
	if info, err := dir.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return "", errors.New("The Compose override path is occupied.")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	option.Volumes = []bindMount{{
		Type: "bind", Source: strings.ReplaceAll(source, "$", "$$"), Target: target,
		ReadOnly: true, Bind: json.RawMessage(`{"create_host_path":false}`),
	}}
	data, err := json.Marshal(map[string]map[string]overrideService{"services": {service: option}})
	if err != nil {
		return "", err
	}
	tmp, err := writeTemp(dir, data)
	if err != nil {
		return "", err
	}
	defer dir.Remove(tmp)
	if err := dir.Rename(tmp, name); err != nil {
		return "", err
	}
	return filepath.Join(dir.Name(), name), checkDirectory(dir)
}

func frozenConfig(policy string, passive bool) string {
	name := "config/frozen/proxy"
	if policy == "lrt-decay" {
		name += "-lrt-decay"
	}
	if !passive {
		name += "-passive-off"
	}
	return name + ".json"
}

func capacityOf(c container) *string {
	if c.NanoCPUs == nil {
		return nil
	}
	switch *c.NanoCPUs {
	case 0:
		return new("full")
	case 500_000_000:
		return new("half")
	case 250_000_000:
		return new("quarter")
	default:
		return nil
	}
}

func (l *lab) apply(ctx context.Context, op operation, containers map[string]container, observed *tracker) (string, error) {
	c := containers[op.worker]
	switch op.path {
	case "/api/worker":
		switch op.action {
		case "not_ready":
			return "Readiness fault requested.", l.signal(ctx, op.worker, "SIGUSR1")
		case "ready":
			return "Readiness fault cleared.", l.signal(ctx, op.worker, "SIGUSR2")
		default:
			return "Worker operation completed.", l.compose(ctx, "", false, op.action, op.worker)
		}
	case "/api/proxy":
		option := overrideService{Command: []string{"-policy", op.policy, "-seed", "1", "-assignment-log=false"}}
		override, err := l.writeOverride("proxy", filepath.Join(l.root, frozenConfig(op.policy, op.passive)), proxyConfig, option)
		if err != nil {
			return "", err
		}
		return "Proxy recreated.", l.recreate(ctx, "proxy", override, false)
	case "/api/reset":
		steps := []string{"Traffic stopped"}
		for _, service := range services {
			if err := l.recreate(ctx, service, "", true); err != nil {
				return "", fmt.Errorf("%s. Could not recreate %s: %w", strings.Join(steps, ". "), service, err)
			}
			steps = append(steps, service+" recreated")
		}
		return strings.Join(steps, ". ") + ".", nil
	}

	if c.State.Status != "running" {
		return "", errors.New("Start the worker before changing its settings.")
	}
	s := l.workerSettings(c)
	target := settings{op.fault, op.delay}
	if op.path == "/api/fault" {
		switch {
		case op.fault == "off":
			return "Workload fault deactivation requested.", l.signal(ctx, op.worker, "SIGVTALRM")
		case s == target:
			return "Workload fault activation requested.", l.signal(ctx, op.worker, "SIGALRM")
		}
	}

	capacity := op.capacity
	if op.path == "/api/fault" {
		current := capacityOf(c)
		if current == nil {
			return "", errors.New("The worker CPU limit is unknown.")
		}
		capacity, s = *current, target
	}
	previous := observed.logs[op.worker]
	logCtx, cancel := context.WithTimeout(ctx, sampleInterval)
	logs, _, logErr := l.workerLogs(logCtx, op.worker, c, previous)
	cancel()
	source, err := l.writeSettings(s)
	if err != nil {
		return "", err
	}
	var option overrideService
	switch capacity {
	case "half":
		option.CPUs = 0.5
	case "quarter":
		option.CPUs = 0.25
	}
	override, err := l.writeOverride(op.worker, source, workerConfig, option)
	if err != nil {
		return "", err
	}
	if err := l.recreate(ctx, op.worker, override, false); err != nil {
		return "", err
	}
	note := "Worker recreated."
	if logErr != nil {
		note += " Recreating a worker clears any readiness fault."
	} else if logs.notReady {
		note += " Recreating the worker cleared the readiness fault."
	}
	if op.path == "/api/fault" {
		if err := l.waitHealthy(ctx, healthURLs[slices.Index(workers[:], op.worker)]); err != nil {
			return "", fmt.Errorf("%s %w", note, err)
		}
		checked, _, own := l.inspect(ctx)
		if !own.Held || checked[op.worker].State.Status != "running" || l.workerSettings(checked[op.worker]) != target {
			return "", errors.New(note + " Could not confirm the new worker settings for activation.")
		}
		return note + " Workload fault activation requested.", l.signal(ctx, op.worker, "SIGALRM")
	}
	return note, nil
}

func (l *lab) waitHealthy(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	tick := time.NewTicker(sampleInterval)
	defer tick.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if res, err := l.client.Do(req); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("The worker did not answer its health check in time.")
		case <-tick.C:
		}
	}
}
