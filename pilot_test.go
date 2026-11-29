package repo_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestComposeCPUPinning(t *testing.T) {
	want := map[string]string{"k6": "0,1", "proxy": "2", "worker1": "3", "worker2": "4", "worker3": "5"}
	file, err := os.Open("deploy/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	services := make(map[string]map[string]string)
	header := regexp.MustCompile(`^  ([^ #][^:]*):(?:\s|$)`)
	property := regexp.MustCompile(`^    (cpuset|profiles|image):\s*(.*)$`)
	scanner := bufio.NewScanner(file)
	inServices, service := false, ""
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			inServices, service = line == "services:", ""
		}
		if !inServices {
			continue
		}
		if match := header.FindStringSubmatch(line); match != nil {
			service = strings.Trim(match[1], "\"'")
			if _, ok := want[service]; !ok || services[service] != nil {
				t.Fatalf("unknown or repeated Compose service %q", service)
			}
			services[service] = make(map[string]string)
			continue
		}
		if match := property.FindStringSubmatch(line); match != nil && service != "" {
			if _, exists := services[service][match[1]]; exists {
				t.Fatalf("%s declares %s twice", service, match[1])
			}
			services[service][match[1]] = strings.Trim(strings.TrimSpace(match[2]), "\"'")
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	used := make(map[string]string)
	for service, cpuset := range want {
		got := services[service]["cpuset"]
		if got != cpuset {
			t.Fatalf("%s cpuset = %q, want %q", service, got, cpuset)
		}
		for _, cpu := range strings.Split(got, ",") {
			if cpu == "6" || cpu == "7" || used[cpu] != "" {
				t.Errorf("%s uses reserved or shared CPU %s", service, cpu)
			}
			used[cpu] = service
		}
	}
	if k6 := services["k6"]; k6["profiles"] != "[pilot]" || k6["image"] != "grafana/k6:2.4.0" {
		t.Errorf("k6 profile or image differs from contract: %v", k6)
	}
}

func TestPilotScript(t *testing.T) {
	script, err := os.ReadFile("experiments/pilot.sh")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, env, diagnostic, existing string
		exit, k6Exit                    int
	}{
		{name: "missing-name", diagnostic: "Usage:", exit: 2},
		{name: "extra-argument", diagnostic: "Usage:", exit: 2},
		{name: "invalid-name", diagnostic: "Usage:", exit: 2},
		{name: "missing-rate", env: "RATE=", diagnostic: "RATE", exit: 2},
		{name: "invalid-rate", env: "RATE=0", diagnostic: "RATE", exit: 2},
		{name: "missing-vus", env: "VUS=", diagnostic: "VUS", exit: 2},
		{name: "invalid-vus", env: "VUS=-1", diagnostic: "VUS", exit: 2},
		{name: "missing-duration", env: "DURATION=", diagnostic: "DURATION", exit: 2},
		{name: "invalid-duration", env: "DURATION=1m", diagnostic: "DURATION", exit: 2},
		{name: "zero-duration", env: "DURATION=0s", diagnostic: "DURATION", exit: 2},
		{name: "short-warmup", env: "WARMUP=29s", diagnostic: "WARMUP", exit: 2},
		{name: "long-warmup", env: "WARMUP=61s", diagnostic: "WARMUP", exit: 2},
		{name: "fractional-warmup", env: "WARMUP=30.5s", diagnostic: "WARMUP", exit: 2},
		{name: "existing-env", existing: "env", diagnostic: "Output already exists", exit: 2},
		{name: "existing-summary", existing: "summary", diagnostic: "Output already exists", exit: 2},
		{name: "locked-project", diagnostic: "Cannot acquire the pilot lock", exit: 1},
		{name: "success"},
		{name: "custom-load", env: "POLICY=quote\"\\\n\t\x01"},
		{name: "k6-threshold-failed", k6Exit: 99, exit: 99},
		{name: "stopped-worker-k6-failed", env: "STOPPED_SERVICE=worker2", diagnostic: "worker2 is not running", k6Exit: 99, exit: 99},
		{name: "stopped-worker-k6-passed", env: "STOPPED_SERVICE=worker2", diagnostic: "worker2 is not running", exit: 1},
		{name: "missing-worker", env: "MISSING_SERVICE=worker2", diagnostic: "worker2 has no inspectable container", exit: 1},
		{name: "uninspectable-worker", env: "UNINSPECTABLE_SERVICE=worker2", diagnostic: "worker2 has no inspectable container", exit: 1},
		{name: "missing-cpuset", env: "NO_CPUSET=worker2", diagnostic: "worker2 has an empty cpuset_cpus", exit: 1},
		{name: "unready-proxy", env: "HTTP_CODE=503", diagnostic: "after 30 attempts", exit: 1},
		{name: "failed-build", env: "UP_EXIT=1", exit: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "repo with spaces")
			raw := filepath.Join(root, "results", "raw")
			bin := filepath.Join(dir, "bin")
			log := filepath.Join(dir, "calls")
			scriptPath := filepath.Join(root, "experiments", "pilot.sh")
			lock := filepath.Join(raw, ".pilot-lock")
			for _, path := range []string{raw, bin, filepath.Dir(scriptPath)} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write := func(path string, body []byte) {
				t.Helper()
				if err := os.WriteFile(path, body, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write(scriptPath, script)
			write(filepath.Join(bin, "docker"), []byte(pilotDockerStub))
			write(filepath.Join(bin, "curl"), []byte("#!/bin/bash\nprintf 'curl %s\\n' \"$*\" >> \"$CALL_LOG\"\nprintf '%s' \"${HTTP_CODE:-200}\"\n"))
			write(filepath.Join(bin, "sleep"), []byte("#!/bin/bash\nprintf 'sleep %s\\n' \"$*\" >> \"$CALL_LOG\"\n"))
			for _, command := range []string{"date", "dirname", "mkdir", "rmdir"} {
				realPath, err := exec.LookPath(command)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(realPath, filepath.Join(bin, command)); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{tc.name}
			var extraEnv []string
			if tc.env != "" {
				extraEnv = append(extraEnv, tc.env)
			}
			switch tc.name {
			case "missing-name":
				args = nil
			case "extra-argument":
				args = append(args, "extra")
			case "invalid-name":
				args[0] = "../invalid"
			case "custom-load":
				extraEnv = append(extraEnv, "SEED=0x2", "RATE=0200", "VUS=050", "WARMUP=60s", "DURATION=060s")
			case "locked-project":
				if err := os.Mkdir(lock, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			existing := filepath.Join(raw, tc.name+"-"+tc.existing+".json")
			if tc.existing != "" {
				write(existing, []byte("keep"))
			}
			cmd := exec.Command(scriptPath, args...)
			cmd.Dir = dir
			cmd.Env = append([]string{"PATH=" + bin, "CALL_LOG=" + log, "RATE=200", "VUS=50", "DURATION=60s", fmt.Sprintf("K6_EXIT=%d", tc.k6Exit)}, extraEnv...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			exit := 0
			if err != nil {
				var status *exec.ExitError
				if !errors.As(err, &status) {
					t.Fatal(err)
				}
				exit = status.ExitCode()
			}
			if exit != tc.exit || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Fatalf("exit = %d, want %d with %q on stderr; stdout:\n%s\nstderr:\n%s", exit, tc.exit, tc.diagnostic, output, &stderr)
			}
			calls, err := os.ReadFile(log)
			if tc.exit == 2 || tc.name == "locked-project" {
				if !os.IsNotExist(err) {
					t.Fatalf("validation reached Docker or curl: %s (%v)", calls, err)
				}
				if tc.existing != "" {
					if got, err := os.ReadFile(existing); err != nil || string(got) != "keep" {
						t.Fatalf("existing output changed: %q (%v)", got, err)
					}
				}
				if tc.name == "locked-project" {
					if info, err := os.Stat(lock); err != nil || !info.IsDir() || !strings.Contains(stderr.String(), tc.diagnostic+": "+lock) {
						t.Fatalf("expected existing lock directory %q on stderr and on disk: %v\n%s", lock, err, &stderr)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			trace := string(calls)
			if !strings.HasPrefix(trace, "--profile pilot down --remove-orphans\nup -d --build proxy worker1 worker2 worker3\n") ||
				!strings.HasSuffix(trace, "--profile pilot down --remove-orphans\n") {
				t.Fatalf("expected fresh setup and teardown:\n%s", trace)
			}
			if _, err := os.Stat(lock); !os.IsNotExist(err) {
				t.Fatalf("pilot lock leaked: %v", err)
			}
			if tc.name == "unready-proxy" || tc.name == "failed-build" {
				if tc.name == "unready-proxy" && (strings.Count(trace, "curl ") != 30 || strings.Count(trace, "sleep 1\n") != 29) {
					t.Errorf("expected 30 requests and 29 one-second waits:\n%s", trace)
				}
				if strings.Contains(trace, "--profile pilot run") {
					t.Fatalf("k6 started before the lab was ready:\n%s", trace)
				}
				if _, err := os.Stat(filepath.Join(raw, tc.name+"-env.json")); !os.IsNotExist(err) {
					t.Errorf("expected no environment record: %v", err)
				}
				return
			}
			checkPilotEnv(t, raw, tc.name, trace, tc.k6Exit)
		})
	}
}

func TestPilotK6Script(t *testing.T) {
	script, err := os.ReadFile("experiments/k6/pilot.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"measured_successful_requests: ['count>=10000']", "scenario.name === 'measure'"} {
		if !strings.Contains(string(script), want) {
			t.Errorf("pilot.js is missing %q", want)
		}
	}
	if !regexp.MustCompile(`measure:\s*\{[^}]*startTime: __ENV\.WARMUP`).Match(script) {
		t.Error("pilot.js measure scenario must start after __ENV.WARMUP")
	}
}

func checkPilotEnv(t *testing.T, raw, name, trace string, wantExit int) {
	t.Helper()
	k6Name := "cloudadapt-k6-" + name
	policy, seed, rate, vus, warmup, duration := "rr", "1", "200", "50", "30s", "60s"
	wantSeed := "1"
	if name == "custom-load" {
		policy, seed, rate, vus, warmup, duration = "quote\"\\\n\t\x01", "0x2", "0200", "050", "60s", "060s"
		wantSeed = `"0x2"`
	}
	wantRun := "--profile pilot run --no-deps --name " + k6Name + " k6 run -e TARGET=http://proxy:8080 -e RATE=" + rate +
		" -e WARMUP=" + warmup + " -e DURATION=" + duration + " -e VUS=" + vus + " --summary-export=/results/" + name + "-summary.json /scripts/pilot.js\n"
	if !strings.Contains(trace, wantRun) || !strings.Contains(trace, "seed="+seed+"\n") ||
		!strings.Contains(trace, "http://127.0.0.1:18080/light\n"+wantRun) {
		t.Fatalf("unexpected pilot invocation:\n%s", trace)
	}
	contents, err := os.ReadFile(filepath.Join(raw, name+"-env.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Name      string
		StartedAt string `json:"started_at"`
		ExitCode  int    `json:"k6_exit_code"`
		Docker    struct {
			ServerVersion string `json:"server_version"`
			OS            string `json:"operating_system"`
			NCPU          int
			MemTotalBytes uint64 `json:"mem_total_bytes"`
		}
		Load struct {
			Policy, Warmup, Duration string
			Seed                     json.RawMessage
			Rate                     int `json:"rate_per_s"`
			VUs                      int
		}
		Containers []struct {
			Name, Image, Status string
			CPUSet              string `json:"cpuset_cpus"`
		}
	}
	decoder := json.NewDecoder(strings.NewReader(string(contents)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || !json.Valid(contents) {
		t.Fatalf("invalid environment JSON: %v\n%s", err, contents)
	}
	if _, err := time.Parse(time.RFC3339, manifest.StartedAt); err != nil || !strings.HasSuffix(manifest.StartedAt, "Z") ||
		manifest.Name != name || manifest.ExitCode != wantExit {
		t.Errorf("invalid run identity or exit code:\n%s", contents)
	}
	if docker := manifest.Docker; docker.ServerVersion != "stub-version" || docker.OS != "Stub \"Docker\"" ||
		docker.NCPU != 8 || docker.MemTotalBytes != 8589934592 {
		t.Errorf("unexpected Docker metadata: %+v", docker)
	}
	if load := manifest.Load; load.Policy != policy || string(load.Seed) != wantSeed ||
		load.Rate != 200 || load.Warmup != warmup || load.Duration != duration || load.VUs != 50 {
		t.Errorf("unexpected load metadata: %+v", load)
	}
	wantCPU := map[string]string{"proxy": "2", "worker1": "3", "worker2": "4", "worker3": "5", k6Name: "0,1"}
	if name == "missing-cpuset" {
		wantCPU["worker2"] = ""
	}
	if name == "missing-worker" || name == "uninspectable-worker" {
		delete(wantCPU, "worker2")
	}
	for _, container := range manifest.Containers {
		cpus, exists := wantCPU[container.Name]
		wantStatus := "running"
		if container.Name == k6Name || (container.Name == "worker2" && strings.HasPrefix(name, "stopped-worker-")) {
			wantStatus = "exited"
		}
		if !exists || container.CPUSet != cpus || container.Image != "stub:"+container.Name || container.Status != wantStatus {
			t.Errorf("unexpected container: %+v", container)
		}
		delete(wantCPU, container.Name)
	}
	if len(wantCPU) != 0 {
		t.Errorf("missing containers: %v", wantCPU)
	}
}

const pilotDockerStub = `#!/bin/bash
set -eu
case "$1" in
    compose)
        [[ $2 == -f && $3 == */deploy/compose.yaml && $4 == --project-name && $5 == cloudadapt ]]
        shift 5
        printf '%s\n' "$*" >> "$CALL_LOG"
        case "$1" in
            up) [[ -n $POLICY ]]; printf 'seed=%s\n' "$SEED" >> "$CALL_LOG"; exit "${UP_EXIT:-0}" ;;
            ps)
                if [[ $2 == -a ]]; then
                    shift
                elif [[ $3 == "${STOPPED_SERVICE:-}" ]]; then
                    exit 0
                fi
                [[ $2 == -q ]]
                if [[ $3 != "${MISSING_SERVICE:-}" ]]; then printf 'id-%s\n' "$3"; fi
                ;;
            --profile) if [[ $3 == run ]]; then exit "${K6_EXIT:-0}"; fi ;;
            down) ;;
            *) exit 70 ;;
        esac
        ;;
    info)
        [[ $2 == --format && $3 == *'.ServerVersion'*'.OperatingSystem'*'.NCPU'*'.MemTotal'* ]]
        printf '%s\n' '{"server_version":"stub-version","operating_system":"Stub \"Docker\"","ncpu":8,"mem_total_bytes":8589934592}'
        ;;
    inspect)
        [[ $2 == --format && $3 == *'.Name'*'.Config.Image'*'"status":{{json .State.Status}},'*'.HostConfig.CpusetCpus'* ]] || exit 71
        name=${4#id-}
        [[ $name != "${UNINSPECTABLE_SERVICE:-}" ]] || exit 71
        case "$4" in
            id-proxy) cpu=2 ;;
            id-worker1) cpu=3 ;;
            id-worker2) cpu=4 ;;
            id-worker3) cpu=5 ;;
            cloudadapt-k6-*) cpu=0,1 ;;
            *) exit 71 ;;
        esac
        if [[ $name == "${NO_CPUSET:-}" ]]; then cpu=; fi
        status=running
        if [[ $name == "${STOPPED_SERVICE:-}" || $name == cloudadapt-k6-* ]]; then status=exited; fi
        printf '{"name":"%s","image":"stub:%s","status":"%s","cpuset_cpus":"%s"}\n' "$name" "$name" "$status" "$cpu"
        ;;
    *) exit 72 ;;
esac
`
