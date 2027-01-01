package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// A run's agents can leave directories without their owner's write permission in the run's
// directory: the go command makes its module cache's directories 0555, so a cache a run keeps in
// its checkout (GOMODCACHE under .factory-scratch, say) cannot be emptied by a host that is not
// root, and the run's removal failed, its transcripts' receipts with it. removeRunDir removes such
// a tree, entering and changing nothing outside it.

// maxUnlockDepth bounds how deep removeRunDir goes into a run's directory (each level holds a
// file descriptor): deeper, the removal fails and says so.
const maxUnlockDepth = 256

// dirID is what tells an open directory's mount: its device, and on Linux the mount's id
// (statx's STATX_MNT_ID_UNIQUE or STATX_MNT_ID), which also tells apart two mounts of one device
// (a bind mount). ino is for errors and tests.
type dirID struct {
	dev, ino, mnt uint64
	hasMnt        bool
}

// sameMount says whether a and b are on the same mount: the same device and, when both have one,
// the same mount id. A test replaces it.
var sameMount = func(a, b dirID) bool {
	if a.dev != b.dev {
		return false
	}
	return !a.hasMnt || !b.hasMnt || a.mnt == b.mnt
}

// identify reads the open directory fd's dirID and owner.
func identify(fd int) (dirID, uint32, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return dirID{}, 0, err
	}
	id := dirID{dev: uint64(st.Dev), ino: uint64(st.Ino)} //nolint:unconvert // Dev and Ino differ in type by platform
	id.mnt, id.hasMnt = mountID(fd)
	return id, st.Uid, nil
}

// removeRunDir removes dir, a run's directory, in a removal that takes all of it (its container
// stopped and removed); a dir already gone is removed. It works only through directories it opened
// itself, each without following a symlink, and checks each one's mount before it reads, changes
// or removes anything in it: the run directory must be on its parent's mount, and nothing on
// another mount is entered or removed. In a directory of the host user's, on that mount, it gives
// the directory its owner's write and search permission if it lacks them (the go command's 0555),
// then removes what is in it: a file, symlink or other entry is unlinked as it is (never followed,
// never changed: a file a hard link shares keeps its mode and content), a directory emptied the same
// way first. A directory not the host user's, on another mount, unreadable or more than
// maxUnlockDepth deep is left, and the removal fails, saying so: one that left something is never
// one that succeeded.
func removeRunDir(dir string) error {
	parent, err := unix.Open(filepath.Dir(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("opening the run directory's parent: %w", err)
	}
	defer func() { _ = unix.Close(parent) }()
	return removeDirIn(parent, dir)
}

// removeDirIn is removeRunDir for dir in parent, its open parent directory.
func removeDirIn(parent int, dir string) error {
	pid, _, err := identify(parent)
	if err != nil {
		return err
	}
	base := filepath.Base(dir)
	fd, err := openDirAt(parent, base)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening the run directory: %w", err) // a symlink or not a directory included
	}
	root, _, err := identify(fd)
	if err != nil {
		_ = unix.Close(fd)
		return err
	}
	if !sameMount(pid, root) {
		_ = unix.Close(fd)
		return fmt.Errorf("%s: a mount of its own: left as it is", dir)
	}
	if err := emptyDir(os.NewFile(uintptr(fd), dir), dir, root, os.Geteuid(), 0); err != nil {
		return err
	}
	if err := unix.Unlinkat(parent, base, unix.AT_REMOVEDIR); err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	return nil
}

// emptyDir removes everything in the open directory f (at p, for errors), depth levels below the
// run directory, whose dirID is root, as removeRunDir says. It closes f.
func emptyDir(f *os.File, p string, root dirID, uid, depth int) error {
	defer func() { _ = f.Close() }()
	fd := int(f.Fd())
	id, owner, err := identify(fd)
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	switch { // before anything in it is read or changed
	case !sameMount(root, id):
		return fmt.Errorf("%s: on another mount: left as it is", p)
	case int(owner) != uid:
		return fmt.Errorf("%s: not the host user's: left as it is", p)
	case depth > maxUnlockDepth:
		return fmt.Errorf("%s: more than %d directories deep: left as it is", p, maxUnlockDepth)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	if perm := uint32(st.Mode) & 0o7777; perm&0o300 != 0o300 { //nolint:unconvert // Mode differs in type by platform
		if err := unix.Fchmod(fd, perm|0o300); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	var names []string
	for {
		batch, err := f.Readdirnames(512)
		names = append(names, batch...)
		if errors.Is(err, io.EOF) || (err == nil && len(batch) == 0) {
			break
		}
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	var errs []error
	for _, n := range names {
		cp := filepath.Join(p, n)
		child, err := openDirAt(fd, n)
		switch {
		case refused(err): // a file, a symlink, another entry or gone: unlinked as it is
			if err := unix.Unlinkat(fd, n, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				errs = append(errs, fmt.Errorf("%s: %w", cp, err))
			}
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", cp, err))
			continue
		}
		if err := emptyDir(os.NewFile(uintptr(child), cp), cp, root, uid, depth+1); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := unix.Unlinkat(fd, n, unix.AT_REMOVEDIR); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cp, err))
		}
	}
	return errors.Join(errs...)
}
