package runrecord

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/jsonkeys"
)

func configPath(root, name string) (string, error) {
	check := func(path string) bool {
		if !strings.HasPrefix(path, "config/") {
			return false
		}
		for part := range strings.SplitSeq(path, "/") {
			if part == ".." || strings.HasPrefix(part, ".env") || strings.Contains(part, ".tfstate") ||
				strings.HasSuffix(part, ".tfvars") || strings.HasSuffix(part, ".tfvars.json") {
				return false
			}
		}
		return true
	}
	invalid := fmt.Errorf("config path %q must name a file under config/", name)
	if !check(name) {
		return "", invalid
	}
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(physicalRoot, name))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(physicalRoot, resolved)
	if err != nil || !check(relative) {
		return "", invalid
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", invalid
	}
	return resolved, nil
}

func ConfigHash(root string, paths ...string) (string, error) {
	if len(paths) == 0 {
		paths = []string{"config/proxy.compose.json", "config/worker.json"}
	} else if len(paths) != 2 {
		return "", errors.New("config hash requires proxy and worker paths")
	}
	configs := make(map[string]any)
	for i, key := range []string{"proxy", "worker"} {
		path, err := configPath(root, paths[i])
		if err != nil {
			return "", fmt.Errorf("%s config: %w", key, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		if err := jsonkeys.Check(data, key == "proxy"); err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return "", fmt.Errorf("%s: %w", path, errors.New("trailing data after JSON"))
		}
		configs[key] = value
	}
	data, err := json.Marshal(configs)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func GitCommit(root string) (string, error) {
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		output, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", args[0], err)
		}
		return strings.TrimSpace(string(output)), nil
	}
	commit, err := git("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	status, err := git("status", "--porcelain", "--untracked-files=all", "--", "cmd", "internal", "config", "deploy", "experiments", "rust", ":(exclude)rust/target", "go.mod", "go.sum")
	if status != "" {
		commit += "-dirty"
	}
	return commit, err
}

func readJSON[T any](path string) (T, error) {
	var value T
	file, err := os.Open(path)
	if err != nil {
		return value, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return value, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return value, errors.New("trailing data after JSON")
	}
	return value, nil
}
