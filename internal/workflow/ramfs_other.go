//go:build !linux

package workflow

import "errors"

// isRAMBacked: run containers are Linux; elsewhere a RAM-only directory cannot be confirmed.
func isRAMBacked(string) (bool, error) {
	return false, errors.New("cannot confirm a RAM-backed directory on this operating system")
}
