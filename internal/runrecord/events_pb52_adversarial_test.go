package runrecord

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPB52ArchivesEventsWithoutAnyProxyEvent(t *testing.T) {
	dir := t.TempDir()
	journal := filepath.Join(dir, "phases.jsonl")
	const phases = `{"event":"run_start","time":"2026-12-03T00:00:01Z"}
{"event":"run_end","time":"2026-12-03T00:01:11Z"}
`
	if err := os.WriteFile(journal, []byte(phases), 0600); err != nil {
		t.Fatal(err)
	}
	const logs = "proxy-1 | 2026-12-03T00:00:00Z listening on :8080\n"
	if err := os.WriteFile(filepath.Join(dir, "services.log"), []byte(logs), 0600); err != nil {
		t.Fatal(err)
	}

	reasons := BuildEvents(dir, journal, FaultPlan{})
	want := []string{"proxy log has no readiness_changed event"}
	if !reflect.DeepEqual(reasons, want) {
		t.Errorf("run validity reasons = %q, want %q", reasons, want)
	}
	data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != phases {
		t.Errorf("archive = %q, want the host run boundaries %q", data, phases)
	}
	t.Logf("wrote both run boundaries despite invalidation: %s", reasons)
}
