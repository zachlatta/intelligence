package devboxsecrets

import "syscall"

// Filesystem magic numbers (statfs f_type) of RAM-backed filesystems.
const (
	tmpfsMagic = 0x01021994
	ramfsMagic = 0x858458f6
)

func isRAMFS(path string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return false, err
	}
	t := int64(st.Type)
	return t == tmpfsMagic || t == ramfsMagic, nil
}
