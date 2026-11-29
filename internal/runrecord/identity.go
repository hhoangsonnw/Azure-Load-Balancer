package runrecord

import (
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
)

func ConfigHash(root string) (string, error) {
	configs := make(map[string]any)
	for key, name := range map[string]string{"proxy": "proxy.compose.json", "worker": "worker.json"} {
		path := filepath.Join(root, "config", name)
		value, err := readJSON[any](path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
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
	status, err := git("status", "--porcelain", "--untracked-files=all", "--", "cmd", "internal", "config", "deploy", "experiments", "go.mod", "go.sum")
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
