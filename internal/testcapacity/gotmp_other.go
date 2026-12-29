//go:build !linux

package testcapacity

func inMemory(string) bool { return false }
func noExec(string) bool   { return false }
