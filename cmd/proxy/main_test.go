package main

import (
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
