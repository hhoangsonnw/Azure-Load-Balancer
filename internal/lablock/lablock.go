// Package lablock coordinates exclusive access to the local Compose lab.
package lablock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// FD carries a campaign's lock through exec to the runs it starts.
const FD = 9

type Info struct {
	Kind     string
	PID      int
	Checkout string
	Started  time.Time
}

type HeldError struct{ Holder Info }

func (e *HeldError) Error() string {
	h := e.Holder
	if h.Kind == "" {
		return "lab is locked (holder details unavailable)"
	}
	return fmt.Sprintf("lab is locked by %s (PID %d, checkout %s, started %s)",
		h.Kind, h.PID, h.Checkout, h.Started.Format(time.RFC3339))
}

func Path() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".cloudadapt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "lab.lock"), nil
}

// Acquire attempts the exclusive lock once. The file is close-on-exec.
func Acquire(path string, info Info) (*os.File, error) {
	return acquire(path, info, false)
}

func openLock(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, flags|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("lab lock file is a symbolic link: %s", path)
	}
	return file, err
}

func lockExclusive(fd int) error {
	return syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
}

func acquire(path string, info Info, allowInherited bool) (*os.File, error) {
	file, err := openLock(path, os.O_CREATE)
	if err != nil {
		return nil, err
	}
	if err := lockExclusive(int(file.Fd())); err != nil {
		defer file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			if allowInherited && inherited(file) {
				return nil, nil
			}
			var holder Info
			_ = json.NewDecoder(file).Decode(&holder) // The diagnostic may still be getting written.
			err = &HeldError{Holder: holder}
		}
		return nil, err
	}
	if err = file.Truncate(0); err == nil {
		err = json.NewEncoder(file).Encode(info)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// Exec replaces the process with argv, keeping the lock open on FD.
func Exec(path string, info Info, argv []string) error {
	if len(argv) == 0 {
		return errors.New("no command to run")
	}
	file, err := acquire(path, info, true)
	if err != nil {
		return err
	}
	if file != nil {
		defer file.Close()
	}
	command, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if file != nil && int(file.Fd()) != FD {
		if err := moveToFD(int(file.Fd())); err != nil {
			return err
		}
		defer syscall.Close(FD)
	} else if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, FD, syscall.F_SETFD, 0); errno != 0 {
		return errno
	}
	return syscall.Exec(command, argv, os.Environ())
}

// Verify checks that FD carries the lock through a script's re-exec.
func Verify(path string) error {
	file, err := openLock(path, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if !errors.Is(lockExclusive(int(file.Fd())), syscall.EWOULDBLOCK) || !inherited(file) {
		return errors.New("descriptor does not hold the lab lock")
	}
	return nil
}

// Called after a separate open of the lock file was refused by flock.
func inherited(file *os.File) bool {
	var passed, lock syscall.Stat_t
	return syscall.Fstat(FD, &passed) == nil && syscall.Fstat(int(file.Fd()), &lock) == nil &&
		passed.Dev == lock.Dev && passed.Ino == lock.Ino &&
		lockExclusive(FD) == nil
}
