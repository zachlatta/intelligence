package testcapacity

import "syscall"

// inMemory says whether path is on tmpfs or ramfs. A path it cannot read is not.
func inMemory(path string) bool {
	const (
		tmpfs = 0x01021994
		ramfs = 0x858458f6
	)
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return false
	}
	kind := uint32(st.Type) //nolint:gosec // the kernel's magic numbers have 32 bits
	return kind == tmpfs || kind == ramfs
}
