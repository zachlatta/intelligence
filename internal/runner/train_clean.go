package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// A release this young may not be in the list the server sent: it was only just assembled.
	trainCheckoutGrace = 30 * time.Minute
	// Work folders of a command that never came back. The longest command has five hours.
	trainWorkGrace = 6 * time.Hour
	trainTrash     = "trash-"
)

// ErrTrainStuck: something an earlier cleaning put aside could not be deleted.
var ErrTrainStuck = errors.New("release checkouts could not be deleted")

// holdDir takes a lock on the folder dir itself, how being LOCK_SH or LOCK_EX, without waiting. A
// process that dies lets go of it, and it leaves no file behind.
func holdDir(dir string, how int) (func(), error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { letGo(f) }, nil
}

// letGo unlocks f as well as closing it: a child process being started at that moment has a copy of the
// open file, and the lock with it, until its own program runs.
func letGo(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// useCheckout keeps Clean away from dir until the function it returns is called.
func useCheckout(dir string) (func(), error) { return holdDir(dir, syscall.LOCK_SH) }

// Clean removes what tested and abandoned releases left in the release folder: each checkout whose id is
// not in keep, with its receipts, and the work folders of commands that never came back. It never takes
// one that a command here uses, or a new one. What was sent, by lease, and the repository's own copies
// always stay. Checkouts are put aside at once; the deleting goes on after Clean returns.
func (h GitHubTrain) Clean(ctx context.Context, keep []string) error {
	if !h.bound() {
		return errTrainRead
	}
	lock, err := os.OpenFile(filepath.Join(h.Dir, "clean.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return errTrainRead
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil // the last cleaning still deletes
	}
	all, err := os.ReadDir(h.Dir)
	if err != nil {
		letGo(lock)
		return errTrainRead
	}
	stuck := false
	newest := map[string]time.Time{} // by checkout
	files := map[string][]string{}
	for _, d := range all {
		name := d.Name()
		info, err := d.Info()
		if err != nil {
			continue
		}
		id, _, _ := strings.Cut(name, ".")
		switch {
		case strings.HasPrefix(name, trainTrash):
			stuck = true
		case trainHash.MatchString(id):
			files[id] = append(files[id], name)
			if info.ModTime().After(newest[id]) {
				newest[id] = info.ModTime()
			}
		case d.IsDir() && time.Since(info.ModTime()) > trainWorkGrace && slices.ContainsFunc([]string{"triage-", "incoming-", "inverse-", "guard-", "watch-"},
			func(prefix string) bool { return strings.HasPrefix(name, prefix) }):
			h.discard(name)
		}
	}
	for id, names := range files {
		if ctx.Err() != nil {
			break
		}
		if slices.Contains(keep, id) || time.Since(newest[id]) <= trainCheckoutGrace || slices.Contains(names, id) && !h.discard(id) {
			continue
		}
		for _, name := range names {
			if name != id {
				_ = os.Remove(filepath.Join(h.Dir, name))
			}
		}
	}
	go func() {
		defer letGo(lock)
		trash, _ := filepath.Glob(filepath.Join(h.Dir, trainTrash+"*"))
		for _, dir := range trash {
			_ = removeTree(dir) // the next cleaning tries again, and says so
		}
	}()
	if stuck {
		return ErrTrainStuck
	}
	return nil
}

// discard puts a folder no command uses aside, to be deleted.
func (h GitHubTrain) discard(name string) bool {
	dir := filepath.Join(h.Dir, name)
	unlock, err := holdDir(dir, syscall.LOCK_EX)
	if err != nil {
		return false
	}
	defer unlock()
	return os.Rename(dir, filepath.Join(h.Dir, trainTrash+name)) == nil
}
