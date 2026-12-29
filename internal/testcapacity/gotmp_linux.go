package testcapacity

import "golang.org/x/sys/unix"

// inMemory says whether path is on tmpfs or ramfs. A path it cannot read is not.
func inMemory(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	kind := uint32(st.Type) //nolint:gosec // the kernel's magic numbers have 32 bits
	return kind == unix.TMPFS_MAGIC || kind == unix.RAMFS_MAGIC
}

// Go runs the test binaries it builds under GOTMPDIR.
func noExec(path string) bool {
	var st unix.Statfs_t
	return unix.Statfs(path, &st) == nil && st.Flags&unix.ST_NOEXEC != 0
}
