package runner

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Pin the socket inode before dialing. The guest can change the contents
// of io at any moment, including replacing a socket with a symlink.
func guestSocket(name string) (string, func(), error) {
	fd, err := unix.Open(name, unix.O_CLOEXEC|unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		_ = f.Close()
		return "", nil, errors.New("missing guest socket")
	}
	return fmt.Sprintf("/proc/self/fd/%d", fd), func() { _ = f.Close() }, nil
}
