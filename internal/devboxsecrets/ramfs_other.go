//go:build !linux

package devboxsecrets

import "errors"

// isRAMFS: devboxes are Linux; elsewhere a RAM-only directory cannot be confirmed.
func isRAMFS(string) (bool, error) {
	return false, errors.New("cannot confirm a RAM-backed directory on this operating system")
}
