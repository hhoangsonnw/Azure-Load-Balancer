package router

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

const routerConfig = `{
	"backends":[
		{"name":"worker1","url":"http://worker1:8080"},
		{"name":"worker2","url":"https://worker2/"},
		{"name":"worker3","url":"http://worker3"}
	],
	"routes":{"/light":"light","/cpu":"cpu","/io":"io"},
	"server":{"read_header_timeout_ms":5000,"read_timeout_ms":10000,"write_timeout_ms":30000,"idle_timeout_ms":60000,"max_request_bytes":1048576},
	"transport":{"dial_timeout_ms":1000,"response_header_timeout_ms":10000,"idle_conn_timeout_ms":30000,"max_idle_conns_per_host":100}
}`

var halbAblationSwitches = [...]string{"fixed_weights", "ignore_request_class", "score_all_workers"}

func halbAblationJSON(fields string) string {
	return `{"halb":{"reference_latency_ms":{"light":10,"cpu":10,"io":10},"capacity_units":4,` +
		`"cost_units":{"light":1,"cpu":1,"io":1}` + fields + `},` + routerConfig[1:]
}

func loadHALBAblation(t *testing.T, input string) HALBConfig {
	t.Helper()
	cfg, err := LoadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	return *cfg.HALB
}

func TestLoadConfigHALBAblationBooleans(t *testing.T) {
	for _, key := range halbAblationSwitches {
		for _, value := range []string{"true", "false", "null", "0", `"true"`, "{}", "[]"} {
			t.Run(key+"="+value, func(t *testing.T) {
				_, err := LoadConfig(strings.NewReader(halbAblationJSON(`,"` + key + `":` + value)))
				valid := value == "true" || value == "false"
				if (err == nil) != valid || (!valid && !strings.Contains(err.Error(), key)) {
					t.Fatalf("error = %v, want valid = %t with field %q", err, valid, key)
				}
			})
		}
	}
	for _, tc := range []struct{ name, fields, message string }{
		{"unknown", `,"fixed_weight":true`, `unknown field "fixed_weight"`},
		{"repeated", `,"score_all_workers":true,"SCORE_ALL_WORKERS":false`, "repeated JSON key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(strings.NewReader(halbAblationJSON(tc.fields))); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want %q", err, tc.message)
			}
		})
	}
}

func TestLoadConfigHALBAblationConstraints(t *testing.T) {
	for _, tc := range []struct{ name, input, message string }{
		{"fixed and ignore", halbAblationJSON(`,"fixed_weights":true,"ignore_request_class":true`), "at most one"},
		{"fixed and score all", halbAblationJSON(`,"fixed_weights":true,"score_all_workers":true`), "at most one"},
		{"ignore and score all", halbAblationJSON(`,"ignore_request_class":true,"score_all_workers":true`), "at most one"},
		{"unequal costs", strings.Replace(halbAblationJSON(`,"ignore_request_class":true`), `"cpu":1,`, `"cpu":2,`, 1), "cost_units"},
		{"unequal references", strings.Replace(halbAblationJSON(`,"ignore_request_class":true`), `"io":10`, `"io":20`, 1), "reference_latency_ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(strings.NewReader(tc.input)); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want %q", err, tc.message)
			}
		})
	}
}

func TestHALBAblationConfigHash(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	const proxy, worker = "config/proxy.json", "config/worker.json"
	if err := os.WriteFile(filepath.Join(root, worker), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hash := func(t *testing.T, fields string) string {
		t.Helper()
		input := halbAblationJSON(fields)
		loadHALBAblation(t, input)
		if err := os.WriteFile(filepath.Join(root, proxy), []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := runrecord.ConfigHash(root, proxy, worker)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	control := hash(t, "")
	for _, key := range halbAblationSwitches {
		t.Run(key, func(t *testing.T) {
			if got := hash(t, `,"`+key+`":true`); got == control {
				t.Fatalf("config_hash with %s enabled equals the control: %s", key, got)
			}
		})
	}
}

func TestLoadConfigHALB(t *testing.T) {
	const refs = `"reference_latency_ms":{"light":0.5,"cpu":2.25,"io":3}`
	const capacity = `"capacity_units":5`
	const costs = `"cost_units":{"light":3,"cpu":7,"io":11}`
	const errorFlag = `"error_awareness":false`
	const full = "{" + refs + "," + capacity + "," + costs + "," + errorFlag + "}"
	load := func(block string) (Config, error) {
		return LoadConfig(strings.NewReader(strings.Replace(routerConfig, "{", `{"halb":`+block+",", 1)))
	}

	t.Run("absent", func(t *testing.T) {
		cfg, err := LoadConfig(strings.NewReader(routerConfig))
		if err != nil || cfg.HALB != nil {
			t.Fatalf("HALB = %v, error = %v, want absent", cfg.HALB, err)
		}
	})
	t.Run("defaults", func(t *testing.T) {
		cfg, err := load("{" + refs + "," + capacity + "}")
		want := HALBConfig{
			ReferenceLatencyMS: ClassValues[float64]{0.5, 2.25, 3},
			CapacityUnits:      5,
			CostUnits:          ClassValues[int]{1, 4, 2},
			ErrorAwareness:     true,
			SlowStartMS:        30000,
		}
		if err != nil || cfg.HALB == nil || *cfg.HALB != want {
			t.Fatalf("HALB = %+v, error = %v, want %+v", cfg.HALB, err, want)
		}
	})
	t.Run("full", func(t *testing.T) {
		cfg, err := load(full)
		want := HALBConfig{
			ReferenceLatencyMS: ClassValues[float64]{0.5, 2.25, 3},
			CapacityUnits:      5,
			CostUnits:          ClassValues[int]{3, 7, 11},
			SlowStartMS:        30000,
		}
		if err != nil || cfg.HALB == nil || *cfg.HALB != want {
			t.Fatalf("HALB = %+v, error = %v, want %+v", cfg.HALB, err, want)
		}
	})
	reject := func(t *testing.T, input, field string) {
		t.Helper()
		if _, err := load(input); err == nil || !strings.Contains(err.Error(), "halb:") || !strings.Contains(err.Error(), field) {
			t.Fatalf("error = %v, want halb error containing %q", err, field)
		}
	}
	for _, tc := range []struct {
		name, input, field string
	}{
		{"null block", "null", "object"},
		{"array block", "[]", "array"},
		{"number block", "5", "number"},
		{"missing reference", "{" + capacity + "}", "reference_latency_ms"},
		{"missing capacity", "{" + refs + "}", "capacity_units"},
		{"unknown block field", `{"unexpected":true,` + full[1:], "unexpected"},
		{"unknown reference field", strings.Replace(full, refs, `"reference_latency_ms":{"extra":1}`, 1), "extra"},
		{"unknown cost field", strings.Replace(full, costs, `"cost_units":{"extra":1}`, 1), "extra"},
		{"null reference", strings.Replace(full, refs, `"reference_latency_ms":null`, 1), "reference_latency_ms"},
		{"null cost", strings.Replace(full, costs, `"cost_units":null`, 1), "cost_units"},
		{"array cost", strings.Replace(full, costs, `"cost_units":[]`, 1), "cost_units"},
		{"null awareness", strings.Replace(full, errorFlag, `"error_awareness":null`, 1), "error_awareness"},
		{"string awareness", strings.Replace(full, errorFlag, `"error_awareness":"false"`, 1), "error_awareness"},
	} {
		t.Run(tc.name, func(t *testing.T) { reject(t, tc.input, tc.field) })
	}
	for _, value := range []string{"0", "-1", "1.5", "null", `"5"`} {
		t.Run("capacity "+value, func(t *testing.T) {
			reject(t, strings.Replace(full, capacity, `"capacity_units":`+value, 1), "capacity_units")
		})
	}
	for _, tc := range []struct {
		field, object, light, cpu, io string
		invalid                       []string
	}{
		{"reference_latency_ms", refs, "0.5", "2.25", "3", []string{"0", "-1", "1e999", "null", `"1"`}},
		{"cost_units", costs, "3", "7", "11", []string{"0", "-1", "1.5", "null", `"1"`}},
	} {
		for _, class := range []struct{ name, value string }{{"light", tc.light}, {"cpu", tc.cpu}, {"io", tc.io}} {
			t.Run("missing "+tc.field+"."+class.name, func(t *testing.T) {
				entry := `"` + class.name + `":` + class.value
				object := strings.Replace(tc.object, entry+",", "", 1)
				object = strings.Replace(object, ","+entry, "", 1)
				reject(t, strings.Replace(full, tc.object, object, 1), tc.field+"."+class.name)
			})
			for _, value := range tc.invalid {
				t.Run(tc.field+"."+class.name+"="+value, func(t *testing.T) {
					entry := `"` + class.name + `":`
					object := strings.Replace(tc.object, entry+class.value, entry+value, 1)
					reject(t, strings.Replace(full, tc.object, object, 1), tc.field)
				})
			}
		}
	}
}

func TestConfigRepeatedKeysLoadConfig(t *testing.T) {
	_, err := LoadConfig(strings.NewReader(strings.TrimSuffix(routerConfig, "}") + `,"server":{},"SERVER":{}}`))
	const want = `repeated JSON key "server"`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("LoadConfig error = %v, want %q", err, want)
	}
}

func TestConfigRepeatedKeysRoutesException(t *testing.T) {
	input := strings.Replace(routerConfig, `"routes":{"/light":"light","/cpu":"cpu","/io":"io"}`, `"routes":{"/light":"light","/Light":"cpu"}`, 1)
	cfg, err := LoadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatalf("LoadConfig error = %v, want legal case-distinct route paths", err)
	}
	if len(cfg.Routes) != 2 || cfg.Routes["/light"] != "light" || cfg.Routes["/Light"] != "cpu" {
		t.Fatalf("routes = %#v, want both /light and /Light", cfg.Routes)
	}
}

func TestConfigRepeatedKeysConfigFiles(t *testing.T) {
	for _, path := range []string{"../../config/proxy.compose.json", "../../config/proxy.json"} {
		t.Run(path, func(t *testing.T) {
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := LoadConfig(file); err != nil {
				t.Fatalf("LoadConfig(%s): %v", path, err)
			}
		})
	}
}

func TestSlowStartConfig(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        int
	}{
		{name: "default", want: 30000},
		{name: "explicit", value: "1250", want: 1250},
		{name: "zero", value: "0"},
		{name: "negative", value: "-1"},
		{name: "fraction", value: "1.5"},
		{name: "string", value: `"5"`},
		{name: "null", value: "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := `"reference_latency_ms":{"light":1,"cpu":2,"io":3},"capacity_units":5`
			if tc.value != "" {
				fields += `,"slow_start_ms":` + tc.value
			}
			body := strings.Replace(routerConfig, "{", `{"halb":{`+fields+`},`, 1)
			cfg, err := LoadConfig(strings.NewReader(body))
			if tc.want == 0 {
				if err == nil || !strings.Contains(err.Error(), "slow_start_ms") {
					t.Fatalf("error = %v, want slow_start_ms error", err)
				}
			} else if err != nil || cfg.HALB == nil || cfg.HALB.SlowStartMS != tc.want {
				t.Fatalf("HALB = %+v, error = %v, want slow_start_ms %d", cfg.HALB, err, tc.want)
			}
		})
	}
}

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

func TestLoadConfigBackendWeight(t *testing.T) {
	for _, tt := range []struct {
		name, field string
		want        int
		wantError   string
	}{
		{name: "omitted", want: 1},
		{name: "null", field: `,"weight":null`, want: 1},
		{name: "valid", field: `,"weight":5`, want: 5},
		{name: "max sum", field: `,"weight":` + strconv.Itoa(math.MaxInt-2), want: math.MaxInt - 2},
		{name: "zero", field: `,"weight":0`, wantError: "backends[0].weight"},
		{name: "negative", field: `,"weight":-1`, wantError: "backends[0].weight"},
		{name: "fraction", field: `,"weight":1.5`, wantError: "weight"},
		{name: "string", field: `,"weight":"1"`, wantError: "weight"},
		{name: "overflowing sum", field: `,"weight":` + strconv.Itoa(math.MaxInt), wantError: "sum of backend weights"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const name = `"name":"worker1"`
			input := strings.Replace(routerConfig, name, name+tt.field, 1)
			cfg, err := LoadConfig(strings.NewReader(input))
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("error = %v, want %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Backends[0].Weight; got != tt.want {
				t.Errorf("weight = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestLoadConfigLRTEWMAAlpha(t *testing.T) {
	for _, tt := range []struct {
		name, value string
		want        float64
	}{
		{name: "omitted", want: 0.2},
		{"null", "null", 0.2},
		{"fraction", "0.005", 0.005},
		{"upper bound", "1", 1},
		{"zero", "0", 0},
		{"negative", "-0.2", 0},
		{"above one", "1.01", 0},
		{"non-number", `"0.2"`, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := routerConfig
			if tt.value != "" {
				input = `{"lrt_ewma_alpha":` + tt.value + "," + input[1:]
			}
			cfg, err := LoadConfig(strings.NewReader(input))
			if tt.want == 0 {
				if err == nil || !strings.Contains(err.Error(), "lrt_ewma_alpha") {
					t.Fatalf("error = %v, want lrt_ewma_alpha", err)
				}
				return
			}
			if err != nil || cfg.LRTEWMAAlpha != tt.want {
				t.Fatalf("alpha = %g, error = %v, want %g", cfg.LRTEWMAAlpha, err, tt.want)
			}
		})
	}
}

func TestLoadConfigForwardDeadline(t *testing.T) {
	for _, tt := range []struct {
		name, deadline, header, write string
		want                          int64
		fields                        []string
	}{
		{name: "omitted", want: 15000},
		{name: "null", deadline: "null", want: 15000},
		{name: "explicit", deadline: "12000", want: 12000},
		{name: "zero", deadline: "0", fields: []string{"transport.forward_deadline_ms"}},
		{name: "negative", deadline: "-1", fields: []string{"transport.forward_deadline_ms"}},
		{name: "duration overflow", deadline: "9223372036855", fields: []string{"transport.forward_deadline_ms"}},
		{name: "header equality", deadline: "10000", fields: []string{"transport.response_header_timeout_ms", "transport.forward_deadline_ms"}},
		{name: "header one millisecond inside", deadline: "10001", want: 10001},
		{name: "write equality", deadline: "20000", fields: []string{"server.read_timeout_ms", "transport.forward_deadline_ms", "server.write_timeout_ms"}},
		{name: "write one millisecond inside", deadline: "19999", want: 19999},
		{name: "default header equality", header: "15000", fields: []string{"transport.response_header_timeout_ms", "transport.forward_deadline_ms"}},
		{name: "default write equality", write: "25000", fields: []string{"server.read_timeout_ms", "transport.forward_deadline_ms", "server.write_timeout_ms"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := routerConfig
			if tt.deadline != "" {
				input = strings.Replace(input, `"transport":{`, `"transport":{"forward_deadline_ms":`+tt.deadline+",", 1)
			}
			if tt.header != "" {
				input = strings.Replace(input, `"response_header_timeout_ms":10000`, `"response_header_timeout_ms":`+tt.header, 1)
			}
			if tt.write != "" {
				input = strings.Replace(input, `"write_timeout_ms":30000`, `"write_timeout_ms":`+tt.write, 1)
			}
			cfg, err := LoadConfig(strings.NewReader(input))
			if len(tt.fields) > 0 {
				for _, field := range tt.fields {
					if err == nil || !strings.Contains(err.Error(), field) {
						t.Errorf("error = %v, want field %s", err, field)
					}
				}
				return
			}
			if err != nil || cfg.Transport.ForwardDeadlineMS != tt.want {
				t.Fatalf("deadline = %d, error = %v, want %d", cfg.Transport.ForwardDeadlineMS, err, tt.want)
			}
		})
	}
}

func TestLoadConfigProxySettings(t *testing.T) {
	for _, key := range []string{
		"read_header_timeout_ms", "read_timeout_ms", "write_timeout_ms", "idle_timeout_ms",
		"max_request_bytes", "dial_timeout_ms", "response_header_timeout_ms",
		"idle_conn_timeout_ms", "max_idle_conns_per_host",
	} {
		for _, value := range []string{"missing", "null", "0", "-1", "9223372036855"} {
			if value == "9223372036855" && !strings.HasSuffix(key, "_ms") {
				continue
			}
			t.Run(key+"/"+value, func(t *testing.T) {
				field := "\"" + key + "\":"
				pattern := regexp.MustCompile(field + `\d+`)
				input := pattern.ReplaceAllString(routerConfig, field+value)
				if value == "missing" {
					pattern = regexp.MustCompile("," + field + `\d+|` + field + `\d+,`)
					input = pattern.ReplaceAllString(routerConfig, "")
				}
				if _, err := LoadConfig(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("error = %v, want field %s", err, key)
				}
			})
		}
	}
	for _, test := range []struct{ input, field string }{
		{strings.Replace(routerConfig, "\"server\":{", "\"server\":{\"unexpected\":1,", 1), "unexpected"},
		{strings.Replace(routerConfig, "\"transport\":{", "\"transport\":{\"unexpected\":1,", 1), "unexpected"},
		{strings.Replace(routerConfig, "{", "{\"listen\":null,", 1), "listen"},
		{strings.Replace(routerConfig, "{", "{\"listen\":\"\",", 1), "listen"},
		{regexp.MustCompile(`,"?\s*"server":\{[^}]*\}`).ReplaceAllString(routerConfig, ""), "server"},
		{regexp.MustCompile(`,"?\s*"transport":\{[^}]*\}`).ReplaceAllString(routerConfig, ""), "transport"},
		{regexp.MustCompile(`"server":\{[^}]*\}`).ReplaceAllString(routerConfig, `"server":null`), "server"},
		{regexp.MustCompile(`"transport":\{[^}]*\}`).ReplaceAllString(routerConfig, `"transport":null`), "transport"},
	} {
		if _, err := LoadConfig(strings.NewReader(test.input)); err == nil || !strings.Contains(err.Error(), test.field) {
			t.Errorf("error = %v, want field %s", err, test.field)
		}
	}
}
