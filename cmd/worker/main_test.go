package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigOverrides(t *testing.T) {
	wantDefaults := Config{Listen: "worker", LightBytes: 256, CPUBytes: 1024, CPURounds: 20000, IOBytes: 512, IOWaitMS: 20}
	if cfg, err := parseConfig([]string{"-listen", "worker"}); err != nil || cfg != wantDefaults {
		t.Fatalf("defaults: got %+v, error %v; want %+v", cfg, err, wantDefaults)
	}
	path := writeConfig(t, `{"listen":"file","light_bytes":1,"cpu_bytes":2,"cpu_rounds":3,"io_bytes":4,"io_wait_ms":5}`)
	want := Config{Listen: "file", LightBytes: 1, CPUBytes: 2, CPURounds: 3, IOBytes: 4, IOWaitMS: 5}
	if cfg, err := parseConfig([]string{"-config", path}); err != nil || cfg != want {
		t.Fatalf("file: got %+v, error %v; want %+v", cfg, err, want)
	}
	want.Listen = "flag"
	if cfg, err := parseConfig([]string{"-listen", "flag", "-config", path}); err != nil || cfg != want {
		t.Fatalf("flag override: got %+v, error %v; want %+v", cfg, err, want)
	}
	const wantListenError = "listen address required (-listen or config listen)"
	if _, err := parseConfig([]string{"-config", path, "-listen="}); err == nil || err.Error() != wantListenError {
		t.Fatalf("empty listen override: got %v, want %q", err, wantListenError)
	}
	partial := writeConfig(t, `{"listen":"worker","cpu_rounds":3}`)
	wantDefaults.CPURounds = 3
	if cfg, err := parseConfig([]string{"-config", partial}); err != nil || cfg != wantDefaults {
		t.Fatalf("partial file: got %+v, error %v; want %+v", cfg, err, wantDefaults)
	}
}

func TestConfigRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name, input, message string
	}{
		{"zero light bytes", `{"light_bytes":0}`, "light_bytes must be > 0"},
		{"negative cpu bytes", `{"cpu_bytes":-1}`, "cpu_bytes must be > 0"},
		{"zero cpu rounds", `{"cpu_rounds":0}`, "cpu_rounds must be > 0"},
		{"negative io bytes", `{"io_bytes":-1}`, "io_bytes must be > 0"},
		{"zero io wait", `{"io_wait_ms":0}`, "io_wait_ms must be > 0"},
		{"overflowing io wait", `{"io_wait_ms":9223372036855}`, "io_wait_ms exceeds the maximum timer duration"},
		{"null workload", `{"light_bytes":null}`, "light_bytes must be > 0"},
		{"null listen", `{"listen":null}`, "listen must be a string"},
		{"unknown", `{"extra":1}`, `unknown field "extra"`},
		{"trailing", `{} {}`, "expected a single JSON object"},
		{"malformed", `{"light_bytes":`, "unexpected EOF"},
		{"null config", `null`, "expected a single JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig([]string{"-config", writeConfig(t, tc.input), "-listen", "worker"})
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got %v, want error containing %q", err, tc.message)
			}
		})
	}
}

func writeConfig(t *testing.T, input string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.json")
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
