//go:build !unix

package server

func isResourceExhausted(error) bool { return false }
