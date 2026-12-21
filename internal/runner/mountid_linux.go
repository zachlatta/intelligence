package runner

import "golang.org/x/sys/unix"

// mountID is the id of the mount the open file fd is on (statx: the unique id where the kernel has
// one, else the reusable one); false where the kernel says neither (before Linux 5.8).
func mountID(fd int) (uint64, bool) {
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID_UNIQUE|unix.STATX_MNT_ID, &stx); err != nil {
		return 0, false
	}
	if stx.Mask&(unix.STATX_MNT_ID_UNIQUE|unix.STATX_MNT_ID) == 0 {
		return 0, false
	}
	return stx.Mnt_id, true
}
