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

// openGuest opens the regular file name in dir, a container's io directory or one directly in it,
// without following a link in either's place or waiting for one that is no file.
func openGuest(dir, name string) (*os.File, error) {
	// From dir's parent: dir itself may be the container's to replace.
	root, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return openRootRegular(root, filepath.Join(filepath.Base(dir), name))
}

// readGuest is the content of what openGuest opens, refused when it is over maxGuestFile.
func readGuest(dir, name string) ([]byte, error) {
	f, err := openGuest(dir, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxGuestFile+1))
	if err == nil && len(b) > maxGuestFile {
		return nil, fmt.Errorf("%s is over %d MiB", name, maxGuestFile>>20)
	}
	return b, err
}
