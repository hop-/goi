//go:build unix

package server

import (
	"errors"
	"syscall"
)

// isResourceExhausted reports file-descriptor and buffer exhaustion, which
// clear up when other connections close.
func isResourceExhausted(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM) ||
		errors.Is(err, syscall.ECONNABORTED)
}
