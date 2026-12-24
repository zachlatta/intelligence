//go:build !linux

package agylease

import "errors"

// supervise: only a Linux host holds leased logins in RAM (devboxsecrets).
func supervise(_, _ []string) (int, error) { return 0, errors.New("only on Linux") }
