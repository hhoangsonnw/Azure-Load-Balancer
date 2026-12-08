package runrecord

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFrozenConfigRejectsArchiveChanges(t *testing.T) {
	const (
		frozen = "config/frozen"
		worker = "config/worker.json"
	)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join("../..", frozen))
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{worker}
	for _, entry := range entries {
		paths = append(paths, filepath.Join(frozen, entry.Name()))
	}

	type mutation struct {
		name, path, diagnostic string
		data                   []byte // nil removes an existing path.
	}
	cases := []mutation{
		{name: "unchanged"},
		{name: "added", path: filepath.Join(frozen, "extra.json"), data: []byte("{}\n"),
			diagnostic: frozen + " contains"},
	}
	original := make(map[string][]byte, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Join("../..", path))
		if err != nil {
			t.Fatal(err)
		}
		original[path] = data
		// Whitespace keeps the canonical config hash the same.
		cases = append(cases, mutation{
			name: "changed " + path, path: path, data: append([]byte("\n"), data...),
			diagnostic: path + " SHA-256",
		})
		if path != worker {
			cases = append(cases, mutation{name: "removed " + path, path: path, diagnostic: frozen + " contains"})
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cwd := filepath.Join(root, "internal", "runrecord")
			for _, dir := range []string{cwd, filepath.Join(root, frozen)} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for path, data := range original {
				if err := os.WriteFile(filepath.Join(root, path), data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.path != "" {
				path := filepath.Join(root, tc.path)
				var err error
				if tc.data == nil {
					err = os.Remove(path)
				} else {
					err = os.WriteFile(path, tc.data, 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
			}

			// Run only the existing freeze test against the temporary repository layout.
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestFrozenConfig$", "-test.v")
			cmd.Dir = cwd
			output, err := cmd.CombinedOutput()
			if tc.diagnostic == "" {
				if err != nil || !strings.Contains(string(output), "--- PASS: TestFrozenConfig") {
					t.Fatalf("unchanged archive: %v\n%s", err, output)
				}
				return
			}
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 ||
				!strings.Contains(string(output), tc.diagnostic) {
				t.Fatalf("expected freeze failure containing %q, got %v\n%s", tc.diagnostic, err, output)
			}
		})
	}
}
