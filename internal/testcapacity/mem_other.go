//go:build !linux && !darwin

package testcapacity

func hostMemoryBytes() uint64 { return 0 }
