//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly)

package sqlite

// acquireLock is a no-op where syscall.Flock doesn't exist (Windows and
// others): it doesn't stop a second process. Open logs a warning.
func acquireLock(path string) (*dirLock, error) {
	return &dirLock{path: path, unsupported: true}, nil
}
