//go:build !linux

package runner

// mountID is unknown off Linux: there removeRunDir tells mounts apart by device alone, which a
// bind mount of the same device does not change.
func mountID(int) (uint64, bool) { return 0, false }
