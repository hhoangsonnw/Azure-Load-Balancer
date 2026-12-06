package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func TestLRTVariantDecayPolicyFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.json")
	write := func(fields string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("{"+fields+halbAdversarialProxyFields), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	decayArgs := []string{"-config", path, "-policy", "lrt-decay"}
	if _, err := parseConfig(decayArgs); err == nil || !strings.Contains(err.Error(), "-policy lrt-decay requires an lrt_decay config block") {
		t.Fatalf("missing lrt_decay block error = %v", err)
	}

	write(`"lrt_decay":{"idle_ms":10000},`)
	cfg, err := parseConfig(decayArgs)
	if err != nil {
		t.Fatal(err)
	}
	if policy := cfg.newPolicy(router.NewRegistry(cfg.Backends)); cfg.policy != "lrt-decay" {
		t.Errorf("policy name = %q, want lrt-decay", cfg.policy)
	} else if _, ok := policy.(*router.LRTDecay); !ok {
		t.Errorf("policy = %T, want LRTDecay", policy)
	}

	cfg, err = parseConfig([]string{"-config", path, "-policy", "lrt"})
	if err != nil {
		t.Fatal(err)
	}
	if policy := cfg.newPolicy(router.NewRegistry(cfg.Backends)); cfg.policy != "lrt" {
		t.Errorf("policy name = %q, want lrt", cfg.policy)
	} else if _, ok := policy.(*router.LeastResponseTime); !ok {
		t.Errorf("policy = %T, want LeastResponseTime", policy)
	}
}

func TestLRTVariantDecayConfigHash(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "config")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	hash := func(idle string) string {
		t.Helper()
		body := `{"lrt_decay":{"idle_ms":` + idle + "}," + halbAdversarialProxyFields
		if err := os.WriteFile(filepath.Join(dir, "proxy.compose.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := runrecord.ConfigHash(root)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if first, second := hash("10000"), hash("10001"); first == second {
		t.Errorf("changing lrt_decay.idle_ms left config_hash = %s", first)
	}
}
