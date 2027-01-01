//go:build !linux

package runner

func guestSocket(string) (string, func(), error) { return "", nil, ErrNoRun }
