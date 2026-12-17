package runrecord

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

type FaultPlan struct {
	Duration       time.Duration
	PassiveEnabled bool `json:"passive_enabled,omitempty"`
	Backends       map[string]string
	Windows        []FaultWindow
}

type FaultWindow struct {
	Service    string
	BeforeLoad bool
	Kill       bool `json:"kill,omitempty"`
	On, Off    time.Duration
}

var decimalSeconds = regexp.MustCompile(`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`)

func PrepareFaults(root, proxyPath, duration, faults string) (FaultPlan, error) {
	var plan FaultPlan
	length, err := time.ParseDuration(duration)
	if err != nil || length <= 0 {
		return plan, fmt.Errorf("invalid DURATION %q", duration)
	}
	plan.Duration = length
	path, err := configPath(root, proxyPath)
	if err != nil {
		return plan, err
	}
	cfg, err := readJSON[struct {
		Backends      []struct{ Name, URL string }
		PassiveHealth json.RawMessage `json:"passive_health"`
	}](path)
	if err != nil {
		return plan, fmt.Errorf("proxy config: %w", err)
	}
	trimmedPassive := bytes.TrimSpace(cfg.PassiveHealth)
	plan.PassiveEnabled = len(trimmedPassive) > 0 && string(trimmedPassive) != "null"
	plan.Backends = make(map[string]string)
	counts := make(map[string]int)
	for _, backend := range cfg.Backends {
		target, err := url.Parse(backend.URL)
		if err != nil {
			return plan, fmt.Errorf("proxy backend %s URL: %w", backend.Name, err)
		}
		service := strings.ToLower(target.Hostname())
		if slices.Contains(workerNames[:], service) {
			plan.Backends[service] = backend.Name
			counts[service]++
		}
	}
	if faults == "" {
		return plan, nil
	}

	parseOffset := func(value string) (time.Duration, error) {
		if decimalSeconds.MatchString(value) {
			if offset, err := time.ParseDuration(value + "s"); err == nil && offset < length {
				return offset, nil
			}
		}
		return 0, fmt.Errorf("FAULTS offset %q must be decimal seconds below DURATION", value)
	}
	for entry := range strings.SplitSeq(faults, ",") {
		parts := strings.Split(entry, ":")
		if len(parts) != 3 || !slices.Contains(workerNames[:], parts[0]) {
			return plan, fmt.Errorf("invalid FAULTS entry %q, expected worker<1|2|3>:<on>:<off>", entry)
		}
		service, on, off := parts[0], parts[1], parts[2]
		if counts[service] != 1 {
			return plan, fmt.Errorf("FAULTS worker %s must map to one backend URL in the proxy config", service)
		}
		if on == "kill" {
			at, err := parseOffset(off)
			if err != nil {
				return plan, err
			}
			plan.Windows = append(plan.Windows, FaultWindow{Service: service, Kill: true, On: at, Off: length})
			continue
		}
		window := FaultWindow{Service: service, BeforeLoad: on == "start", Off: length}
		if !window.BeforeLoad {
			window.On, err = parseOffset(on)
			if err != nil {
				return plan, err
			}
		}
		if off != "end" {
			window.Off, err = parseOffset(off)
			if err != nil {
				return plan, err
			}
		}
		if window.Off <= window.On {
			return plan, fmt.Errorf("FAULTS deactivation must follow activation in %q", entry)
		}
		plan.Windows = append(plan.Windows, window)
	}
	slices.SortFunc(plan.Windows, func(a, b FaultWindow) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.On, b.On))
	})
	for i := 1; i < len(plan.Windows); i++ {
		a, b := plan.Windows[i-1], plan.Windows[i]
		if a.Service == b.Service && (a.Kill || b.Kill || a.Off > b.On) {
			return plan, fmt.Errorf("FAULTS windows overlap for %s", a.Service)
		}
	}
	return plan, nil
}

// KilledServices returns the set of worker service names with a `:kill:` fault entry.
func KilledServices(faults string) map[string]bool {
	killed := make(map[string]bool)
	if faults == "" {
		return killed
	}
	for entry := range strings.SplitSeq(faults, ",") {
		parts := strings.Split(entry, ":")
		if len(parts) == 3 && parts[1] == "kill" && slices.Contains(workerNames[:], parts[0]) {
			killed[parts[0]] = true
		}
	}
	return killed
}

func LoadFaultPlan(path string) (FaultPlan, error) {
	return readJSON[FaultPlan](path)
}
