package lablock_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

func TestLabLockAdversarialPathChangedWhileHeld(t *testing.T) {
	// File locks cover an inode. Replacing its path makes a different inode lockable.
	for _, change := range []string{"unlink file", "replace file", "replace directory", "redirect directory"} {
		t.Run(change, func(t *testing.T) {
			path := lockPath(t)
			acquire(t, path)
			dir := filepath.Dir(path)
			var err error
			switch change {
			case "unlink file":
				err = os.Remove(path)
			case "replace file":
				other := filepath.Join(dir, "replacement")
				if err := os.WriteFile(other, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				err = os.Rename(other, path)
			default:
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				if change == "replace directory" {
					err = os.Mkdir(dir, 0o700)
				} else {
					err = os.Symlink(t.TempDir(), dir)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			second, err := lablock.Acquire(path, lablock.Info{Kind: "second actor"})
			if err != nil {
				t.Fatalf("new inode at %s after %s should be independently lockable: %v", path, change, err)
			}
			second.Close()
		})
	}
}

func TestLabLockAdversarialSymlinkDoesNotRewriteTarget(t *testing.T) {
	path := lockPath(t)
	target := filepath.Join(t.TempDir(), "unrelated.json")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	file, err := lablock.Acquire(path, holder)
	if file != nil {
		file.Close()
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err == nil || string(data) != "original" {
		t.Fatalf("acquire through a symlink = %v, target now %q", err, data)
	}
}

func TestLabLockAdversarialSameInodeSymlinkIsRefused(t *testing.T) {
	path := lockPath(t)
	acquire(t, path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	file, err := lablock.Acquire(alias, lablock.Info{Kind: "second actor"})
	if file != nil {
		file.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "lock file is a symbolic link") {
		t.Fatalf("same-inode alias should be refused as a link, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("linked lock target changed: %q, %v", after, err)
	}
}
