package runner

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func openedID(t *testing.T, p string) dirID {
	t.Helper()
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("%s: %v", p, err)
	}
	defer func() { _ = unix.Close(fd) }()
	id, _, err := identify(fd)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// On Linux a directory's mount is its statx mount id: two directories of one tree are on the same
// mount, and a mount the system already has (procfs) is not on the root's. No test makes a mount.
func TestMountIDsTellMountsApart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	a, b := openedID(t, dir), openedID(t, filepath.Join(dir, "sub"))
	if !a.hasMnt {
		t.Skip("this kernel gives no mount ids (before Linux 5.8)")
	}
	if !sameMount(a, b) {
		t.Fatalf("one tree on two mounts: %+v %+v", a, b)
	}
	if proc := openedID(t, "/proc"); sameMount(openedID(t, "/"), proc) {
		t.Fatalf("/proc taken for the root's mount: %+v", proc)
	}
}
