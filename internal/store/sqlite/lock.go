package sqlite

import (
	"errors"
	"sync"
)

// LockFileName is the data-directory lock file (R-30).
const LockFileName = "goi.lock"

// ErrDataDirInUse is returned by Open while another goi process (or
// another open Store in this process) holds the data directory (R-30).
var ErrDataDirInUse = errors.New("data directory is in use by another goi process")

// dirLock is an exclusive lock on a data directory, held from Open to
// Close.
type dirLock struct {
	path        string
	mu          sync.Mutex
	release     func() error // nil once released
	unsupported bool
}

// Release drops the lock. Calls after the first return nil.
func (l *dirLock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.release == nil {
		return nil
	}
	err := l.release()
	l.release = nil
	return err
}
