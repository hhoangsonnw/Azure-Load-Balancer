package lablock_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

func TestLabLockAdversarialPathChangedWhileHeld(t *testing.T) {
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
			if err == nil {
				second.Close()
				t.Fatalf("second actor acquired %s after %s while the first still held its descriptor", path, change)
			}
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

func TestLabLockAdversarialSameInodeSymlinkStillContends(t *testing.T) {
	path := lockPath(t)
	acquire(t, path)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	file, err := lablock.Acquire(alias, lablock.Info{Kind: "second actor"})
	if file != nil {
		file.Close()
	}
	var held *lablock.HeldError
	if !errors.As(err, &held) || held.Holder != holder {
		t.Fatalf("same-inode alias should report the existing holder, got %v", err)
	}
}
