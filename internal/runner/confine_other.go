//go:build !linux

package runner

import "errors"

// Run containers are Linux: only there can a repository's setup run (confine_linux.go).
const (
	confineArg0 = "intelligence-confine"
	confineExe  = "/nonexistent/intelligence-confine"
)

func keepMemoryPrivate() error { return errors.New("only on Linux") }
