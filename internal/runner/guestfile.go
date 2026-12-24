package runner

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// What a container leaves in its io directory the host reads only through here. Anything in it can
// be made to be anything else at any time: a FIFO or a device that never answers, a link to a file
// of the host's, or a file with no end.

// maxGuestFile is more than any status or result a runner writes.
const maxGuestFile = 32 << 20

// openGuest opens the regular file rel (a name, or a directory of io's and a name) in the container's
// io directory ioDir. The root is ioDir itself, a mount point the container cannot replace, and never the
// run's directory above it, which holds the run's record.
func openGuest(ioDir, rel string) (*os.File, error) {
	root, err := os.OpenRoot(ioDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return openRootRegular(root, rel)
}

// readGuestResult reads name from dir, a directory a command in the container made directly in its io
// directory for its result.
func readGuestResult(dir, name string) ([]byte, error) {
	return readGuest(filepath.Dir(dir), filepath.Join(filepath.Base(dir), name))
}

// readGuest is the content of what openGuest opens, refused when it is over maxGuestFile.
func readGuest(ioDir, rel string) ([]byte, error) {
	f, err := openGuest(ioDir, rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxGuestFile+1))
	if err == nil && len(b) > maxGuestFile {
		return nil, fmt.Errorf("%s is over %d MiB", rel, maxGuestFile>>20)
	}
	return b, err
}
