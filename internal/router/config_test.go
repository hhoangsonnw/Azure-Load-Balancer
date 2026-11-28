package router

import (
	"strings"
	"testing"
)

const routerConfig = `{
	"backends":[
		{"name":"worker1","url":"http://worker1:8080"},
		{"name":"worker2","url":"https://worker2/"},
		{"name":"worker3","url":"http://worker3"}
	],
	"routes":{"/light":"light","/cpu":"cpu","/io":"io"}
}`

func TestLoadConfig(t *testing.T) {
	with := func(old, new string) string { return strings.Replace(routerConfig, old, new, 1) }
	for _, tt := range []struct {
		name, input, field string
	}{
		{name: "valid", input: routerConfig},
		{"no backends", `{"backends":[],"routes":{"/light":"light"}}`, "backends"},
		{"empty name", with(`"name":"worker1"`, `"name":""`), "name"},
		{"duplicate name", with(`"name":"worker2"`, `"name":"worker1"`), "name"},
		{"relative URL", with("http://worker1:8080", "worker1"), "url"},
		{"scheme", with("http://worker1:8080", "ftp://worker1"), "url"},
		{"missing host", with("http://worker1:8080", "http://:8080"), "url"},
		{"malformed URL", with("http://worker1:8080", "http://%"), "url"},
		{"path", with("http://worker1:8080", "http://worker1/light"), "url"},
		{"userinfo", with("http://worker1:8080", "http://user:pw@worker1:8080"), "url"},
		{"escaped path", with("http://worker1:8080", "http://worker1/%2F"), "url"},
		{"query", with("http://worker1:8080", "http://worker1?q=1"), "url"},
		{"empty query", with("http://worker1:8080", "http://worker1?"), "url"},
		{"fragment", with("http://worker1:8080", "http://worker1#part"), "url"},
		{"empty fragment", with("http://worker1:8080", "http://worker1#"), "url"},
		{"empty routes", with(`{"/light":"light","/cpu":"cpu","/io":"io"}`, "{}"), "routes"},
		{"relative route", with("/light", "light"), "light"},
		{"unknown class", with(`:"light"`, `:"other"`), "/light"},
		{"unknown field", with(`"backends":`, `"other":true,"backends":`), "other"},
		{"unknown backend field", with(`"name":"worker1"`, `"name":"worker1","other":true`), "other"},
		{"trailing object", routerConfig + " {}", "config"},
		{"trailing junk", routerConfig + " junk", "config"},
		{"null config", "null", "config"},
		{"null backends", `{"backends":null,"routes":{"/light":"light"}}`, "backends"},
		{"null backend", `{"backends":[null],"routes":{"/light":"light"}}`, "backends[0]"},
		{"null name", with(`"name":"worker1"`, `"name":null`), "name"},
		{"null URL", with(`"http://worker1:8080"`, "null"), "url"},
		{"null routes", with(`{"/light":"light","/cpu":"cpu","/io":"io"}`, "null"), "routes"},
		{"null class", with(`:"light"`, ":null"), "/light"},
		{"array", "[]", "config"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadConfig(strings.NewReader(tt.input))
			if tt.field != "" {
				if err == nil || !strings.Contains(err.Error(), tt.field) {
					t.Fatalf("error = %v, want field %q", err, tt.field)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Backends) != 3 || cfg.Backends[0].Name != "worker1" ||
				cfg.Backends[1].URL.String() != "https://worker2/" || cfg.Backends[2].Name != "worker3" {
				t.Errorf("unexpected backends: %v", cfg.Backends)
			}
			if class, ok := cfg.Routes.Classify("/light"); !ok || class != ClassLight {
				t.Errorf("Classify(/light) = %q, %t", class, ok)
			}
		})
	}
}
