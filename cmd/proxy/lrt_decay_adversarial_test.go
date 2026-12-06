package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func TestLRTVariantAdversarialPolicyFlag(t *testing.T) {
	const idle = 17 * time.Millisecond
	const base = "../../config/proxy.json"
	if _, err := parseConfig([]string{"-config", base, "-policy", "lrt-decay"}); err == nil ||
		!strings.Contains(err.Error(), "lrt_decay") {
		t.Fatalf("lrt-decay without a block: error = %v, want missing lrt_decay error", err)
	}
	data, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(data), "{", fmt.Sprintf(`{"lrt_decay":{"idle_ms":%d},`, idle.Milliseconds()), 1)
	path := filepath.Join(t.TempDir(), "proxy.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		policy       string
		pickPastIdle int
	}{
		{"lrt", 0},
		{"lrt-decay", 1},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			cfg, err := parseConfig([]string{"-config", path, "-policy", tc.policy})
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				policy := cfg.newPolicy(router.NewRegistry(cfg.Backends))
				observer, ok := policy.(router.LatencyObserver)
				if !ok {
					t.Fatalf("%T does not observe latency", policy)
				}
				eligible := cfg.Backends[:2]
				a, b := eligible[0], eligible[1]
				observer.Observe(router.ClassLight, b, 2*time.Millisecond)
				synctest.Sleep(idle)
				observer.Observe(router.ClassLight, a, time.Millisecond)
				if got, err := policy.Pick(router.ClassLight, eligible); got != a || err != nil {
					t.Fatalf("at configured idle %v: pick = %v, %v, want %s", idle, got, err, a.Name)
				}
				synctest.Sleep(time.Nanosecond)
				if got, err := policy.Pick(router.ClassLight, eligible); got != eligible[tc.pickPastIdle] || err != nil {
					t.Fatalf("past configured idle %v: pick = %v, %v, want %s", idle, got, err, eligible[tc.pickPastIdle].Name)
				}
			})
		})
	}
}

func TestLRTVariantAdversarialConfigHash(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "worker.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	hash := func(body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(config, "proxy.compose.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := runrecord.ConfigHash(root)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	first := hash(`{"lrt_decay":{"idle_ms":17}}`)
	// ConfigHash computes SHA-256 over re-encoded proxy and worker JSON.
	if formatted := hash(`{ "lrt_decay": { "idle_ms": 17 } }`); formatted != first {
		t.Errorf("formatting-only change: hash = %s, want %s", formatted, first)
	}
	if changed := hash(`{"lrt_decay":{"idle_ms":18}}`); changed == first {
		t.Errorf("idle_ms changed from 17 to 18 but hash stayed %s", first)
	}
}
