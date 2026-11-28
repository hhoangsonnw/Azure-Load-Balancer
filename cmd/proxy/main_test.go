package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseConfig(t *testing.T) {
	const config = "../../config/proxy.json"
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	withoutListen := filepath.Join(t.TempDir(), "proxy.json")
	body := strings.Replace(string(data), `"listen": "127.0.0.1:18080",`, "", 1)
	if body == string(data) {
		t.Fatal("could not remove listen from example config")
	}
	if err := os.WriteFile(withoutListen, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name         string
		args         []string
		listen, fail string
	}{
		{name: "required config", fail: "-config"},
		{name: "file address", args: []string{"-config", config}, listen: "127.0.0.1:18080"},
		{name: "override", args: []string{"-config", config, "-listen", "127.0.0.1:18081"}, listen: "127.0.0.1:18081"},
		{name: "flag only", args: []string{"-config", withoutListen, "-listen", "127.0.0.1:18080"}, listen: "127.0.0.1:18080"},
		{name: "missing address", args: []string{"-config", withoutListen}, fail: "listen"},
		{name: "empty override", args: []string{"-config", config, "-listen", ""}, fail: "listen"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := parseConfig(test.args)
			if test.fail != "" {
				if err == nil || !strings.Contains(err.Error(), test.fail) {
					t.Fatalf("error = %v, want %q", err, test.fail)
				}
				return
			}
			if err != nil || cfg.Listen != test.listen {
				t.Fatalf("listen = %q, error = %v, want %q", cfg.Listen, err, test.listen)
			}
		})
	}
}

func TestComposeConfigParity(t *testing.T) {
	host, err := parseConfig([]string{"-config", "../../config/proxy.json"})
	if err != nil {
		t.Fatal(err)
	}
	compose, err := parseConfig([]string{"-config", "../../config/proxy.compose.json"})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(compose.Routes, host.Routes) {
		t.Errorf("Compose routes = %v, want %v", compose.Routes, host.Routes)
	}
	if compose.Server != host.Server {
		t.Errorf("Compose server = %+v, want %+v", compose.Server, host.Server)
	}
	if compose.Transport != host.Transport {
		t.Errorf("Compose transport = %+v, want %+v", compose.Transport, host.Transport)
	}
	if compose.Listen != ":8080" {
		t.Errorf("Compose listen = %q, want :8080", compose.Listen)
	}

	wantURLs := [...]string{"http://worker1:8080", "http://worker2:8080", "http://worker3:8080"}
	if len(compose.Backends) != len(wantURLs) || len(host.Backends) != len(wantURLs) {
		t.Fatalf("backend counts: Compose=%d host=%d, want %d each", len(compose.Backends), len(host.Backends), len(wantURLs))
	}
	for i, backend := range compose.Backends {
		if backend.Name != host.Backends[i].Name || backend.URL.String() != wantURLs[i] {
			t.Errorf("Compose backend %d = %s %s, want %s %s", i, backend.Name, backend.URL, host.Backends[i].Name, wantURLs[i])
		}
	}
}
