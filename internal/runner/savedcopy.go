package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/resources"
)

// Saved copies: what a host keeps so that a start need not download it again, in savedCopiesDirName
// under its state directory, which no container is given. This file is the store, which knows of what a
// copy holds only the branch and commit it is of. There are two kinds: repocopy.go fills it with
// repositories, and setupcopy.go with what a repository's setup made.
//
//   - A copy is a directory named by its copyID, with a record (savedCopyRecord) that lists its files
//     with their sizes and SHA-256. A file the record does not list is not part of the copy, so one
//     that is half-written is never read: the record is written last, by a rename.
//   - Listed files never change. A refresh only adds files and then replaces the record; a copy made
//     anew is made beside the old one and takes its place by a rename.
//   - A start gets bytes of its own (give), each file checked as it is copied: never a mount or a hard
//     link of the copy, so nothing a run does to its files reaches the copy or another run.
//   - Two locks, held as flocks, so by a host client that is being replaced too: fill.lock for whoever
//     changes the store, one at a time on the host, and read.lock, shared by the starts copying out of
//     it and exclusive for the moment a copy is moved out of the way.

const (
	savedCopiesDirName  = "saved-copies"
	savedCopyRecordName = "copy.json"
	savedCopyData       = "data"
	maxSavedCopyRecord  = 1 << 20
	maxSavedCopyFiles   = 512

	// savedCopyAge is how long a copy stays without a refresh. Every start of its repository refreshes
	// it, so one this old is of a repository this host no longer works on.
	savedCopyAge = 72 * time.Hour
	// The host's disk is low under savedCopyFloor free, what the scheduler books for one run
	// (scheduler.DefaultDisk), and all copies together take at most savedCopyTotal; on a disk where
	// that is more than a tenth of it, a tenth. One copy is at most a quarter of the total.
	savedCopyFloor = 20 << 30
	savedCopyTotal = 20 << 30

	savedCopySweep    = time.Hour
	savedCopyLockWait = time.Minute
)

var (
	errNoSavedCopy      = errors.New("no saved copy yet")
	errSavedCopyDamaged = errors.New("the saved copy was damaged")
	errSavedCopyTooBig  = errors.New("over the size a saved copy may have")
	errSavedCopyUnmade  = errors.New("the last try at making a saved copy failed")
	errDiskLow          = errors.New("the host's disk is low")
	errDiskUnread       = errors.New("the host's disk could not be read")

	copyKeyRE       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	savedCopyFileRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// copyID is what a copy is of: one account's, always.
type copyID struct {
	Kind    string `json:"kind"`
	Account int64  `json:"account"`
	Name    string `json:"name"`
}

func (id copyID) key() string {
	sum := sha256.Sum256([]byte(id.Kind + "\n" + strconv.FormatInt(id.Account, 10) + "\n" + id.Name))
	return hex.EncodeToString(sum[:])
}

type savedFile struct {
	Name string `json:"name"`
	File
}

// savedCopyRecord is a copy's copy.json.
type savedCopyRecord struct {
	copyID
	// Branch and Commit are what the copy is of: a repository's default branch and that branch's commit.
	Branch      string      `json:"branch"`
	Commit      string      `json:"commit"`
	Files       []savedFile `json:"files"`
	FilledAt    time.Time   `json:"filled_at"`
	RefreshedAt time.Time   `json:"refreshed_at"`
	// TooBig: it passed the limit when it was last filled, so it holds nothing and is not filled again
	// until this record is as old as a copy may be.
	TooBig bool `json:"too_big,omitempty"`
	// Unmade is why it could not be made from Commit (a setup's only): it holds nothing, and is made again
	// from another commit, or once this record is as old as a copy may be.
	Unmade string `json:"unmade,omitempty"`
}

// empty reports a record that only says why there is no copy.
func (c savedCopyRecord) empty() bool { return c.TooBig || c.Unmade != "" }

func (c savedCopyRecord) bytes() (n int64) {
	for _, f := range c.Files {
		n += f.Bytes
	}
	return n
}

type savedCopies struct {
	dir  string
	now  func() time.Time
	logf func(format string, args ...any)
	disk func(path string) (total, free uint64)
	// entries is how many a saved setup's archive may have; 0: maxArchiveEntries.
	entries int
}

func newSavedCopies(stateDir string, now func() time.Time, logf func(string, ...any)) *savedCopies {
	return &savedCopies{dir: filepath.Join(stateDir, savedCopiesDirName), now: now, logf: logf, disk: resources.DiskSpace}
}

func (s *savedCopies) path(id copyID) string { return filepath.Join(s.dir, id.key()) }

// limits are the space one copy and all of them may take, the free space under which the disk is low, and
// what is free now: errDiskUnread when the disk does not say.
func (s *savedCopies) limits() (one, all, floor, free int64, err error) {
	total, avail := s.disk(s.dir)
	if total == 0 {
		return 0, 0, 0, 0, errDiskUnread
	}
	tenth := int64(total / 10)
	all, floor = min(savedCopyTotal, tenth), min(savedCopyFloor, tenth)
	return all / 4, all, floor, int64(avail), nil
}

// lock takes the store's lock name, shared or exclusive, waiting for it until ctx ends. Closing the
// file releases it, once every process it was handed to has gone too.
func (s *savedCopies) lock(ctx context.Context, name string, how int) (*os.File, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := waitFlock(ctx, f, how); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (s *savedCopies) lockFill(ctx context.Context) (*os.File, error) {
	return s.lock(ctx, "fill.lock", syscall.LOCK_EX)
}

// record reads id's record: errNoSavedCopy without one, errSavedCopyDamaged for one that is not a
// record of id's.
func (s *savedCopies) record(id copyID) (savedCopyRecord, error) {
	var c savedCopyRecord
	root, err := os.OpenRoot(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return c, errNoSavedCopy
	}
	if err != nil {
		return c, err
	}
	defer func() { _ = root.Close() }()
	b, err := readRootRegularBounded(root, savedCopyRecordName, maxSavedCopyRecord)
	if err != nil || json.Unmarshal([]byte(b), &c) != nil || c.copyID != id || len(c.Files) > maxSavedCopyFiles ||
		(!c.empty() && (len(c.Files) == 0 || !shaRE.MatchString(c.Commit) || !ValidBranch(c.Branch))) {
		return savedCopyRecord{}, errSavedCopyDamaged
	}
	for _, f := range c.Files {
		if !savedCopyFileRE.MatchString(f.Name) || f.Bytes < 0 || !sha256RE.MatchString(f.SHA256) {
			return savedCopyRecord{}, errSavedCopyDamaged
		}
	}
	return c, nil
}

// fresh is record for a copy a start or a refresh may use: not one that is too old.
func (s *savedCopies) fresh(id copyID) (savedCopyRecord, error) {
	c, err := s.record(id)
	if err == nil && s.old(c) {
		return savedCopyRecord{}, errNoSavedCopy
	}
	return c, err
}

func (s *savedCopies) old(c savedCopyRecord) bool {
	age := s.now().Sub(c.RefreshedAt)
	return age >= savedCopyAge || age < -time.Hour // a clock that was wrong
}

// give copies id's files into dst, a directory it makes. The caller has seen to it that the start may
// have them. A damaged copy is thrown away, and dst with it.
func (s *savedCopies) give(ctx context.Context, id copyID, dst string) (savedCopyRecord, error) {
	return s.giveAs(ctx, id, dst, copyChecked)
}

// giveAs is give with put to make what the start gets of each file, which must be errSavedCopyDamaged
// when the file is not want.
func (s *savedCopies) giveAs(ctx context.Context, id copyID, dst string, put putFile) (savedCopyRecord, error) {
	c, err := s.copyOut(ctx, id, dst, put)
	if err == nil {
		return c, nil
	}
	_ = removeTree(dst)
	if errors.Is(err, errSavedCopyDamaged) {
		s.logf("runner: the saved copy of %s: %v", id.Name, err)
		if derr := s.discardDamaged(ctx, id, c); derr != nil {
			s.logf("runner: throwing away the saved copy of %s: %v", id.Name, derr)
		}
	}
	return savedCopyRecord{}, err
}

type putFile func(ctx context.Context, src, dst string, want File) error

func (s *savedCopies) copyOut(ctx context.Context, id copyID, dst string, put putFile) (savedCopyRecord, error) {
	read, err := s.lock(ctx, "read.lock", syscall.LOCK_SH)
	if err != nil {
		return savedCopyRecord{}, err
	}
	defer func() { _ = read.Close() }()
	c, err := s.fresh(id)
	if err != nil {
		return c, err
	}
	if c.TooBig {
		return c, fmt.Errorf("the %s is %w", id.Kind, errSavedCopyTooBig)
	}
	if c.Unmade != "" {
		return c, errSavedCopyUnmade
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return c, err
	}
	for _, f := range c.Files {
		if err := put(ctx, filepath.Join(s.path(id), savedCopyData, f.Name), filepath.Join(dst, f.Name), f.File); err != nil {
			return c, err
		}
	}
	return c, nil
}

// copyChecked writes a new file dst with src's bytes, which must be want's. It copies file to file, which
// the kernel does by itself (and, on a filesystem that can, shares the blocks until either is written
// to), and then checks what the start got.
func copyChecked(ctx context.Context, src, dst string, want File) error {
	in, err := openSaved(src, want)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return err
	}
	for err == nil && ctx.Err() == nil {
		_, err = io.CopyN(out, in, 64<<20)
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err = errors.Join(err, out.Close(), ctx.Err()); err != nil {
		return err
	}
	if err := checkFile(dst, &want); err != nil {
		return fmt.Errorf("%w: %v", errSavedCopyDamaged, err)
	}
	return nil
}

// openSaved opens the store's file src, which must have want's size.
func openSaved(src string, want File) (*os.File, error) {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errSavedCopyDamaged, err)
	}
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() != want.Bytes {
		_ = in.Close()
		return nil, fmt.Errorf("%w: %s is not what was saved", errSavedCopyDamaged, filepath.Base(src))
	}
	return in, nil
}

// save writes c, whose files are in dir's data already. The caller holds fill.lock.
func (s *savedCopies) save(dir string, c savedCopyRecord) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, savedCopyRecordName), b, 0o600)
}

// list is the record's files for those in dir's data, once each is on the disk; known are those of an
// earlier record of the same directory, which have not changed.
func (s *savedCopies) list(dir string, known []savedFile) ([]savedFile, error) {
	have := map[string]savedFile{}
	for _, f := range known {
		have[f.Name] = f
	}
	entries, err := os.ReadDir(filepath.Join(dir, savedCopyData))
	if err != nil {
		return nil, err
	}
	var files []savedFile
	for _, e := range entries {
		name := filepath.Join(dir, savedCopyData, e.Name())
		if f, ok := have[e.Name()]; ok {
			files = append(files, f)
			continue
		}
		if !e.Type().IsRegular() || !savedCopyFileRE.MatchString(e.Name()) {
			return nil, fmt.Errorf("%s has no place in a saved copy", e.Name())
		}
		if err := syncFile(name); err != nil {
			return nil, err
		}
		f, err := fileOf(name)
		if err != nil {
			return nil, err
		}
		files = append(files, savedFile{Name: e.Name(), File: *f})
	}
	if len(files) > maxSavedCopyFiles {
		return nil, errors.New("too many files for a saved copy")
	}
	return files, nil
}

func syncFile(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	err = f.Sync()
	return errors.Join(err, f.Close())
}

// dropUnlisted removes from a copy's data what its record does not list: what a refresh that was cut
// short left. The caller holds fill.lock.
func (s *savedCopies) dropUnlisted(c savedCopyRecord) error {
	data := filepath.Join(s.path(c.copyID), savedCopyData)
	entries, err := os.ReadDir(data)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !slices.ContainsFunc(c.Files, func(f savedFile) bool { return f.Name == e.Name() }) {
			if err := os.RemoveAll(filepath.Join(data, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// newDir makes a directory for a copy to be made in, on the store's disk. The caller holds fill.lock.
func (s *savedCopies) newDir() (string, error) { return os.MkdirTemp(s.dir, "new-*") }

// place puts dir in id's place. The caller holds fill.lock.
func (s *savedCopies) place(ctx context.Context, id copyID, dir string) error {
	return s.withoutReaders(ctx, func() (string, error) {
		old, err := s.setAside(id.key())
		if err != nil {
			return "", err
		}
		return old, os.Rename(dir, s.path(id))
	})
}

// discard throws id's copy away. The caller holds fill.lock.
func (s *savedCopies) discard(ctx context.Context, id copyID) error {
	return s.discardKey(ctx, id.key())
}

func (s *savedCopies) discardKey(ctx context.Context, key string) error {
	return s.withoutReaders(ctx, func() (string, error) { return s.setAside(key) })
}

// discardDamaged throws id's copy away unless another has taken the place of the damaged one.
func (s *savedCopies) discardDamaged(ctx context.Context, id copyID, damaged savedCopyRecord) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	fill, err := s.lockFill(ctx)
	if err != nil {
		return err // being filled: what fills it looks at it first, and the next start does again
	}
	defer func() { _ = fill.Close() }()
	if c, err := s.record(id); err == nil && !c.FilledAt.Equal(damaged.FilledAt) {
		return nil
	}
	return s.discard(ctx, id)
}

// withoutReaders runs move while no start is copying out of the store, then removes what it set aside.
func (s *savedCopies) withoutReaders(ctx context.Context, move func() (string, error)) error {
	wait, cancel := context.WithTimeout(ctx, savedCopyLockWait)
	defer cancel()
	read, err := s.lock(wait, "read.lock", syscall.LOCK_EX)
	if err != nil {
		return err
	}
	aside, err := move()
	_ = read.Close()
	if aside != "" {
		err = errors.Join(err, os.RemoveAll(aside))
	}
	return err
}

// setAside moves the copy key to a name no start looks for ("" when there is none).
func (s *savedCopies) setAside(key string) (string, error) {
	aside, err := os.MkdirTemp(s.dir, "old-*")
	if err != nil {
		return "", err
	}
	err = os.Rename(filepath.Join(s.dir, key), filepath.Join(aside, key))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return aside, err
}

// prune throws away what is over the store's limits: what a client that stopped left half-made, copies
// that are damaged or too old, and, while together they take too much or the disk is low, the one
// refreshed longest ago. The caller holds fill.lock; keep is left when only space is short.
func (s *savedCopies) prune(ctx context.Context, keep string) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var errs []error
	var kept []savedCopyRecord
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if !copyKeyRE.MatchString(e.Name()) {
			errs = append(errs, os.RemoveAll(filepath.Join(s.dir, e.Name())))
			continue
		}
		c, err := s.recordAt(e.Name())
		if err != nil || s.old(c) {
			errs = append(errs, s.discardKey(ctx, e.Name()))
			continue
		}
		kept = append(kept, c)
	}
	slices.SortFunc(kept, func(a, b savedCopyRecord) int { return a.RefreshedAt.Compare(b.RefreshedAt) })
	var sum int64
	for _, c := range kept {
		sum += c.bytes()
	}
	for _, c := range kept {
		_, all, floor, free, err := s.limits()
		if err != nil {
			errs = append(errs, err)
			break
		}
		if sum <= all && free >= floor {
			break
		}
		if c.key() == keep || c.bytes() == 0 {
			continue
		}
		s.logf("runner: throwing away the saved copy of %s for its space (%d MB)", c.Name, c.bytes()>>20)
		if err := s.discard(ctx, c.copyID); err != nil {
			errs = append(errs, err)
			continue
		}
		sum -= c.bytes()
	}
	return errors.Join(errs...)
}

// recordAt is record for the copy in the directory key.
func (s *savedCopies) recordAt(key string) (savedCopyRecord, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, key, savedCopyRecordName))
	if err != nil {
		return savedCopyRecord{}, err
	}
	var c savedCopyRecord
	if json.Unmarshal(b, &c) != nil || c.key() != key {
		return savedCopyRecord{}, errSavedCopyDamaged
	}
	return s.record(c.copyID)
}

// sweep prunes now and every savedCopySweep until ctx ends.
func (s *savedCopies) sweep(ctx context.Context) {
	for {
		if exists(s.dir) {
			if err := s.pruneOnce(ctx); err != nil && ctx.Err() == nil {
				s.logf("runner: cleaning up the saved copies: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(savedCopySweep):
		}
	}
}

func (s *savedCopies) pruneOnce(ctx context.Context) error {
	fill, err := s.lockFill(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = fill.Close() }()
	return s.prune(ctx, "")
}

// drop throws away the copies that are gone reports, all but keep (a key). The caller holds fill.lock.
func (s *savedCopies) drop(ctx context.Context, keep string, gone func(copyID) bool) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keep || !copyKeyRE.MatchString(e.Name()) {
			continue
		}
		if c, err := s.recordAt(e.Name()); err == nil && gone(c.copyID) {
			errs = append(errs, s.discardKey(ctx, e.Name()))
		}
	}
	return errors.Join(errs...)
}

// clear throws every copy away: the host's setting is off.
func (s *savedCopies) clear(ctx context.Context) error {
	if !exists(s.dir) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, savedCopyLockWait)
	defer cancel()
	for _, name := range []string{"fill.lock", "read.lock"} {
		f, err := s.lock(ctx, name, syscall.LOCK_EX)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
	}
	return os.RemoveAll(s.dir)
}
