package metrics_test

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// AC-19: the dashboard has each required panel, and its queries name only
// metrics the proxy exports. The HALB fallback counter is exported only for
// the halb policy, so the round-robin fixture exempts it.
func TestDashboard(t *testing.T) {
	data, err := os.ReadFile("../../observability/dashboards/cloudadapt.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Title   string
			Targets []struct{ Expr string }
		}
		Annotations struct {
			List []struct{ Name, Expr string }
		}
	}
	if err := json.Unmarshal(data, &dashboard); err != nil {
		t.Fatal(err)
	}

	server := startProxy(t, nil, nil)
	get(t, server.URL+"/light")
	_, exported := get(t, server.URL+"/metrics")

	var titles, queries []string
	for _, panel := range dashboard.Panels {
		titles = append(titles, panel.Title)
		if len(panel.Targets) == 0 {
			t.Errorf("panel %q has no query", panel.Title)
		}
		for _, target := range panel.Targets {
			queries = append(queries, target.Expr)
		}
	}
	want := []string{"Request rate", "Latency", "Errors", "Routing decisions", "Fallback rate", "Backend state", "Event markers"}
	if !slices.Equal(titles, want) {
		t.Errorf("panels = %q, want %q", titles, want)
	}
	if len(dashboard.Annotations.List) == 0 {
		t.Error("no event marker annotation")
	}
	for _, annotation := range dashboard.Annotations.List {
		queries = append(queries, annotation.Expr)
	}
	// A plain comparison returns the new state, so a change to unhealthy (0) draws
	// no marker. "!= bool" gives 1 for every change.
	markers := []string{dashboard.Annotations.List[0].Expr, queries[len(queries)-len(dashboard.Annotations.List)-1]}
	for _, query := range markers {
		if !strings.Contains(query, "proxy_backend_state != bool proxy_backend_state offset 2s") {
			t.Errorf("event marker query %q does not mark every state change", query)
		}
	}
	name := regexp.MustCompile(`proxy_[a-z_]+`)
	for _, query := range queries {
		for _, metric := range name.FindAllString(query, -1) {
			if metric == "proxy_halb_fallback_total" {
				continue
			}
			base := strings.TrimSuffix(metric, "_bucket")
			if !strings.Contains(exported, "# TYPE "+base+" ") {
				t.Errorf("query %q uses %s, which the proxy does not export", query, metric)
			}
		}
	}
}
