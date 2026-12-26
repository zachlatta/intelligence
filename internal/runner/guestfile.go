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

// maxGuestFile is more than any status or checkpoint record a runner writes. A result has a smaller
// limit (maxAttemptResultBytes).
const maxGuestFile = 32 << 20

// openGuest opens the regular file rel (a name, or a directory of io's and a name) in the container's
// io directory ioDir. The root is ioDir itself, a mount point the container cannot replace, and never the
// run's directory above it, which holds the run's record. It follows no link and waits for no FIFO, in
// the directory's place either, also when the container swaps them meanwhile.
func openGuest(ioDir, rel string) (*os.File, error) {
	dir, name := filepath.Split(rel)
	if dir == "" {
		root, err := os.OpenRoot(ioDir)
		if err != nil {
			return nil, err
		}
		defer func() { _ = root.Close() }()
		return openRootRegular(root, name)
	}
	root, closeRoot, err := openAttemptSubRoot(ioDir, filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	defer closeRoot()
	return openRootRegular(root, name)
}

// readGuestResult reads name, of at most limit bytes, from dir, a directory a command in the container
// made directly in its io directory for its result.
func readGuestResult(dir, name string, limit int64) ([]byte, error) {
	dir = filepath.Clean(dir)
	return readGuest(filepath.Dir(dir), filepath.Join(filepath.Base(dir), name), limit)
}

// readGuest is the content of what openGuest opens, refused when it is over limit bytes.
func readGuest(ioDir, rel string, limit int64) ([]byte, error) {
	f, err := openGuest(ioDir, rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBounded(f, rel, limit)
}

// readBounded is all of f, called name in the error that refuses it when it is over limit bytes.
func readBounded(f *os.File, name string, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is over %d bytes", name, limit)
	}
	return b, nil
}
