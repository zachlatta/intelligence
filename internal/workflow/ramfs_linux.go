package workflow

import "syscall"

// Filesystem magic numbers (statfs f_type) of RAM-backed filesystems.
const (
	tmpfsMagic = 0x01021994
	ramfsMagic = 0x858458f6
)

// isRAMBacked reports whether dir is on a tmpfs or ramfs: its files live in memory only.
func isRAMBacked(dir string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false, err
	}
	t := int64(st.Type)
	return t == tmpfsMagic || t == ramfsMagic, nil
}
