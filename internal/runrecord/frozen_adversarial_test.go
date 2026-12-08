package runrecord

import (
	"encoding/csv"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
			capacity, old := "29", "7"
			if filepath.Base(path) == "proxy-halb-ignore-class.json" {
				capacity, old = "80", "16"
			}
			const key = `"capacity_units": `
			reverted := strings.Replace(string(data), key+capacity, key+old, 1)
			cases = append(cases, mutation{
				name: "old capacity " + path, path: path, data: []byte(reverted),
				diagnostic: "ConfigHash(" + path,
			})
		}
	}
	primary := filepath.Join(frozen, "proxy.json")
	cases = append(cases,
		mutation{name: "old alpha", path: primary, diagnostic: "ConfigHash(" + primary,
			data: []byte(strings.Replace(string(original[primary]), `"lrt_ewma_alpha": 0.2`, `"lrt_ewma_alpha": 0.1`, 1))},
		mutation{name: "different frozen file", path: primary, diagnostic: primary + " SHA-256",
			data: original[filepath.Join(frozen, "proxy-halb-fixed-weights.json")]},
		mutation{name: "identical frozen file", path: primary,
			data: original[filepath.Join(frozen, "proxy-lrt-decay.json")]},
	)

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
					t.Fatalf("expected frozen archive to pass: %v\n%s", err, output)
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

func TestFrozenLRTRecordsKeepPolicyWithSameConfigHash(t *testing.T) {
	for _, suffix := range []string{"", "-passive-off"} {
		t.Run("proxy"+suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runs.csv")
			policies := []string{"lrt", "lrt-decay"}
			for _, policy := range policies {
				proxy := "proxy"
				if policy == "lrt-decay" {
					proxy += "-lrt-decay"
				}
				hash, err := ConfigHash("../..", "config/frozen/"+proxy+suffix+".json", "config/worker.json")
				if err != nil {
					t.Fatal(err)
				}
				env := testEnvironment()
				env.Name, env.Load.Policy, env.ConfigHash = "frozen-"+policy, policy, hash
				if err := Check(path, env.Name); err != nil {
					t.Fatal(err)
				}
				row, _ := evaluate(env, testSummary("100", "100", "0"), nil, []float64{0}, "", true, nil)
				if err := Append(path, row); err != nil {
					t.Fatal(err)
				}
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			rows, err := csv.NewReader(file).ReadAll()
			if err != nil || len(rows) != 3 {
				t.Fatalf("read %d rows, want header and two runs: %v", len(rows), err)
			}
			id := slices.Index(header, "run_id")
			method := slices.Index(header, "policy")
			hash := slices.Index(header, "config_hash")
			for i, policy := range policies {
				if row := rows[i+1]; row[id] != "frozen-"+policy || row[method] != policy {
					t.Errorf("row identity = %s / %s, want frozen-%s / %s", row[id], row[method], policy, policy)
				}
			}
			if rows[1][hash] == "" || rows[1][hash] != rows[2][hash] {
				t.Errorf("expected matching config hashes, got %s and %s", rows[1][hash], rows[2][hash])
			}
		})
	}
}
