//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package sqlite

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// acquireLock takes an exclusive, non-blocking flock on path, creating the
// file. A lock held elsewhere (another process, or another open file
// description in this process) gives ErrDataDirInUse.
func acquireLock(path string) (*dirLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the lock file %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		cerr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.Join(fmt.Errorf("locking %s: %w", path, ErrDataDirInUse), cerr)
		}
		return nil, errors.Join(fmt.Errorf("locking %s: %w", path, err), cerr)
	}
	return &dirLock{path: path, release: func() error {
		// Closing the file drops the flock too; unlock first so the
		// lock is free even if Close reports an error.
		uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		cerr := f.Close()
		if err := errors.Join(uerr, cerr); err != nil {
			return fmt.Errorf("releasing the lock %s: %w", path, err)
		}
		return nil
	}}, nil
}
