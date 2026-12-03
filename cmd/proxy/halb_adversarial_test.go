package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

const adversarialHALBRefs = `"reference_latency_ms":{"light":0.5,"cpu":2,"io":3}`
const adversarialHALBCapacity = `"capacity_units":5`

func TestHALBAdversarialConfigValidation(t *testing.T) {
	const valid = adversarialHALBRefs + "," + adversarialHALBCapacity
	halb := func(fields string) string { return `"halb":{` + fields + "}," }
	for _, tc := range []struct {
		name, fields string
	}{
		{"missing capacity", halb(adversarialHALBRefs)},
		{"fractional cost", halb(valid + `,"cost_units":{"light":1,"cpu":1.5,"io":2}`)},
		{"zero latency", halb(strings.Replace(valid, "0.5", "0", 1))},
		{"negative capacity", halb(strings.Replace(valid, ":5", ":-5", 1))},
		{"unknown field", halb(valid + `,"unknown":true`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := router.LoadConfig(strings.NewReader("{" + tc.fields + halbAdversarialProxyFields))
			if err == nil {
				t.Fatalf("invalid HALB config accepted as %+v", cfg.HALB)
			}
		})
	}

	t.Run("well-typed duplicate either rejected or last value wins", func(t *testing.T) {
		cfg, err := router.LoadConfig(strings.NewReader("{" + halb(valid+`,"error_awareness":true,"error_awareness":false`) + halbAdversarialProxyFields))
		if err == nil && (cfg.HALB == nil || cfg.HALB.ErrorAwareness) {
			t.Error("accepted a duplicate but did not use the last value")
		}
	})
}

func TestHALBConfigRepeatedKeysAccepted(t *testing.T) {
	// The whole config loader and runrecord.ConfigHash accept repeated keys
	// under owner decision OQ-92 (EV-122 and EV-123). A separate item may change this.
	const valid = adversarialHALBRefs + "," + adversarialHALBCapacity
	halb := func(fields string) string { return `"halb":{` + fields + "}," }
	want := router.HALBConfig{
		ReferenceLatencyMS: router.ClassValues[float64]{Light: 0.5, CPU: 2, IO: 3},
		CapacityUnits:      5,
		CostUnits:          router.ClassValues[int]{Light: 1, CPU: 4, IO: 2},
		ErrorAwareness:     true,
		SlowStartMS:        30000,
	}
	for _, tc := range []struct {
		name, fields string
	}{
		{"null block shadowed", `"halb":null,` + halb(valid)},
		{"unknown field shadowed", halb(`"unknown":true`) + halb(valid)},
		{"null capacity ignored", halb(valid + `,"capacity_units":null`)},
		{"required references merged", halb(`"reference_latency_ms":{"light":0.5},"reference_latency_ms":{"cpu":2,"io":3},` + adversarialHALBCapacity)},
		{"unknown cost field shadowed", halb(valid + `,"cost_units":{"unknown":1},"cost_units":{"light":1,"cpu":4,"io":2}`)},
		{"null class cost ignored", halb(valid + `,"cost_units":{"light":1,"cpu":4,"io":2,"io":null}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := router.LoadConfig(strings.NewReader("{" + tc.fields + halbAdversarialProxyFields))
			if err != nil || cfg.HALB == nil || *cfg.HALB != want {
				t.Fatalf("HALB = %+v, error = %v, want %+v", cfg.HALB, err, want)
			}
		})
	}
}

const halbAdversarialProxyFields = `"listen":"127.0.0.1:0",
	"backends":[{"name":"worker","url":"http://worker"}],
	"routes":{"/light":"light","/cpu":"cpu","/io":"io"},
	"server":{"read_header_timeout_ms":5000,"read_timeout_ms":10000,"write_timeout_ms":30000,"idle_timeout_ms":60000,"max_request_bytes":1048576},
	"transport":{"dial_timeout_ms":1000,"response_header_timeout_ms":10000,"idle_conn_timeout_ms":30000,"max_idle_conns_per_host":100}}`

func TestHALBAdversarialStartup(t *testing.T) {
	if len(os.Args) >= 3 && os.Args[2] == "--" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		return
	}

	path := filepath.Join(t.TempDir(), "proxy.json")
	if err := os.WriteFile(path, []byte("{"+halbAdversarialProxyFields), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		args     []string
		exitCode int
		want     []string
	}{
		{"missing block", []string{"-policy", "halb"}, 1, []string{"-policy halb requires a halb config block"}},
		{"help lists HALB and its seed", []string{"-help"}, 0, []string{"p2c, halb", "seed for p2c and halb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			args := append([]string{"-test.run=^TestHALBAdversarialStartup$", "--", "-config", path}, tc.args...)
			out, err := exec.CommandContext(ctx, os.Args[0], args...).CombinedOutput()
			var exit *exec.ExitError
			if tc.exitCode == 0 && err != nil || tc.exitCode != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tc.exitCode) {
				t.Fatalf("startup error = %v, want exit %d\n%s", err, tc.exitCode, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(out), want) {
					t.Errorf("startup output %q does not contain %q", out, want)
				}
			}
		})
	}
}

func TestHALBAdversarialAwarenessAffectsConfigHash(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "config")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	hash := func(flag string) string {
		t.Helper()
		body := `{"halb":{` + adversarialHALBRefs + "," + adversarialHALBCapacity + `,"error_awareness":` + flag + "}," + halbAdversarialProxyFields
		if err := os.WriteFile(filepath.Join(dir, "proxy.compose.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := runrecord.ConfigHash(root)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if enabled, disabled := hash("true"), hash("false"); enabled == disabled {
		t.Errorf("switching error_awareness left config_hash = %s", enabled)
	}
}
