package runner

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// The archives of a saved setup (setupcopy.go): plain tar files, one of a checkout and one of a home. A
// build and module cache is tens of thousands of files, and an archive is one for the store to keep.
//
// They hold directories, regular files and symlinks and nothing else. The host packs them from
// directories a container wrote and unpacks them into a directory of its own making in a new run's work
// directory. It trusts no name, link or mode either way.

const (
	archiveBuffer = 256 << 10
	// maxArchiveDepth bounds how deep packTree goes: each level holds a file descriptor.
	maxArchiveDepth = 256
	maxArchiveLink  = 4 << 10
)

var (
	errBadArchive = errors.New("the saved setup's archive is not one the host makes")
	// It is a way to be too big: what comes of it is the same.
	errTooManyEntries = fmt.Errorf("%w: too many files, directories and links", errSavedCopyTooBig)
	errTokenInCopy    = errors.New("the setup left the token it was given on disk")
)

// setupRoots are the directories a link in an archive may name: the run's checkout name and home, in the work
// directory work, and where the image has its programs, which no container can write.
func setupRoots(work, name string) []string {
	return []string{work + "/home", work + "/" + name, "/usr", "/opt", "/bin", "/sbin", "/lib", "/lib64"}
}

// linkStays reports whether a link at name of the tree at names something in one of roots. What a link
// says is only text (nothing is written through one): this keeps a copy from pointing a run at anything
// but its own files and the image's.
func linkStays(at, name, to string, roots []string) bool {
	if to == "" || len(to) > maxArchiveLink || strings.ContainsRune(to, 0) {
		return false
	}
	if !path.IsAbs(to) {
		to = path.Join(at, path.Dir(name), to)
	}
	to = path.Clean(to)
	return slices.ContainsFunc(roots, func(r string) bool { return to == r || strings.HasPrefix(to, r+"/") })
}

// packing says what packTree reads, where that is in a container, and what may not get into the archive. The host
// sets all of it: nothing here comes from the tree.
type packing struct {
	from  string   // the tree, on the host
	to    string   // the archive to make
	at    string   // where the tree is in a container
	roots []string // setupRoots
	// skip leaves out what is at the slash-separated name, a directory with all that is in it.
	skip func(name string) bool
	// known reports a directory that every checkout has: it is entered, and not itself packed.
	known   func(name string) bool
	secrets []string            // none of these may be in the archive
	space   func(n int64) error // asked as the archive grows, n bytes so far
	entries int                 // how many entries it may have; 0: maxArchiveEntries
}

// The host client holds an archive's directories and links in memory until all its files are written, and every
// run on the host shares that client. So an archive has limits besides its size. A Go module and build cache of
// 2 GB has about 100,000 entries.
const (
	maxArchiveEntries = 250_000
	maxArchiveNames   = 64 << 20 // bytes of all names and links together
)

// tally counts an archive's entries, for the one who packs it and the one who unpacks it alike.
type tally struct{ most, entries, names int }

// add counts h, and reports whether the archive may have it.
func (t *tally) add(h *tar.Header) bool {
	t.entries++
	t.names += len(h.Name) + len(h.Linkname)
	return t.entries <= cmp.Or(t.most, maxArchiveEntries) && t.names <= maxArchiveNames
}

// packTree makes p's archive, and leaves none behind when it fails. It reads the tree through directories it
// opened without following a link, so that whatever is in it, only what is under it is read.
func packTree(ctx context.Context, p packing) (err error) {
	root, err := os.OpenRoot(p.from)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	f, err := os.OpenFile(p.to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err = errors.Join(err, f.Close()); err != nil {
			_ = os.Remove(p.to)
		}
	}()
	out := bufio.NewWriterSize(&scanned{w: f, secrets: p.secrets, space: p.space}, archiveBuffer)
	k := &packer{packing: p, ctx: ctx, count: tally{most: p.entries}, tar: tar.NewWriter(out), buf: make([]byte, archiveBuffer)}
	if err := k.dir(root, "", 0); err != nil {
		return err
	}
	return errors.Join(k.tar.Close(), out.Flush())
}

type packer struct {
	packing
	ctx   context.Context
	count tally
	tar   *tar.Writer
	buf   []byte
}

// header begins the entry h.
func (k *packer) header(h *tar.Header) error {
	if !k.count.add(h) {
		return errTooManyEntries
	}
	return k.tar.WriteHeader(h)
}

func (k *packer) dir(root *os.Root, rel string, depth int) error {
	if depth > maxArchiveDepth {
		return fmt.Errorf("%s is more than %d directories deep", rel, maxArchiveDepth)
	}
	names, err := rootNames(root, cmp.Or(k.count.most, maxArchiveEntries))
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := k.ctx.Err(); err != nil {
			return err
		}
		full := path.Join(rel, name)
		if name == ".git" || (k.skip != nil && k.skip(full)) {
			continue
		}
		fi, err := root.Lstat(name)
		if err != nil {
			return err
		}
		h := &tar.Header{Name: full, Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime().Truncate(time.Second)}
		switch {
		case fi.IsDir():
			err = k.subdir(root, name, h, fi, depth)
		case fi.Mode().IsRegular():
			err = k.file(root, name, h, fi)
		case fi.Mode()&os.ModeSymlink != 0:
			var to string
			if to, err = root.Readlink(name); err == nil && linkStays(k.at, full, to, k.roots) {
				h.Typeflag, h.Linkname = tar.TypeSymlink, to
				err = k.header(h)
			}
		} // and no socket, FIFO or device
		if err != nil {
			return err
		}
	}
	return nil
}

// rootNames are the names in root: errTooManyEntries, without reading on, for more than most.
func rootNames(root *os.Root, most int) ([]string, error) {
	d, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(most + 1)
	if errors.Is(err, io.EOF) {
		err = nil // an empty directory
	}
	if err = errors.Join(err, d.Close()); err != nil {
		return nil, err
	}
	if len(names) > most {
		return nil, errTooManyEntries
	}
	slices.Sort(names)
	return names, nil
}

func (k *packer) subdir(root *os.Root, name string, h *tar.Header, was os.FileInfo, depth int) error {
	sub, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close() }()
	if is, err := sub.Stat("."); err != nil || !os.SameFile(was, is) {
		return fmt.Errorf("%s changed while it was read", h.Name)
	}
	if isGitDir(sub) {
		return nil
	}
	full := h.Name
	if k.known == nil || !k.known(full) {
		h.Typeflag, h.Name = tar.TypeDir, full+"/"
		if err := k.header(h); err != nil {
			return err
		}
	}
	return k.dir(sub, full, depth+1)
}

// isGitDir reports a repository without a checkout, which has its configuration beside its objects.
func isGitDir(d *os.Root) bool {
	for _, name := range []string{"HEAD", "objects", "refs"} {
		if _, err := d.Lstat(name); err != nil {
			return false
		}
	}
	return true
}

func (k *packer) file(root *os.Root, name string, h *tar.Header, was os.FileInfo) error {
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	is, err := f.Stat()
	if err != nil {
		return err
	}
	if !is.Mode().IsRegular() || !os.SameFile(was, is) {
		return fmt.Errorf("%s changed while it was read", h.Name)
	}
	h.Typeflag, h.Size = tar.TypeReg, is.Size()
	if err := k.header(h); err != nil {
		return err
	}
	n, err := io.CopyBuffer(struct{ io.Writer }{k.tar}, struct{ io.Reader }{io.LimitReader(f, h.Size)}, k.buf)
	if err == nil && n != h.Size {
		err = fmt.Errorf("%s changed while it was read", h.Name)
	}
	return err
}

// tokenForms are the ways a gateway token gets written down: as it is, and as the login of a proxy URL is
// sent.
func tokenForms(token string) []string {
	return []string{token, base64.StdEncoding.EncodeToString([]byte("run:" + token))}
}

// scanned passes what is written on to w while it has none of secrets, across writes too, and space
// allows it. An archive's names, links and files are each in it in one piece.
type scanned struct {
	w       io.Writer
	secrets []string
	space   func(n int64) error
	n       int64
	last    []byte // the end of what was written, shorter than the longest secret
}

func (s *scanned) Write(b []byte) (int, error) {
	longest := 0
	for _, secret := range s.secrets {
		longest = max(longest, len(secret))
	}
	if longest > 0 {
		seam := append(s.last, b[:min(len(b), longest-1)]...)
		for _, secret := range s.secrets {
			if bytes.Contains(seam, []byte(secret)) || bytes.Contains(b, []byte(secret)) {
				return 0, errTokenInCopy
			}
		}
		if len(b) < longest-1 {
			s.last = append([]byte(nil), seam[max(0, len(seam)-(longest-1)):]...)
		} else {
			s.last = append([]byte(nil), b[len(b)-(longest-1):]...)
		}
	}
	s.n += int64(len(b))
	if s.space != nil {
		if err := s.space(s.n); err != nil {
			return 0, err
		}
	}
	return s.w.Write(b)
}

// unpackTree unpacks the archive r into dir, a directory that is at in a container once its files are in
// place. Each name must be a plain relative one, each entry a directory, a file or a link that stays
// (linkStays), each mode without set-id or sticky bits: anything else is errBadArchive. What is there already stays
// as it is, nothing is written through a link, and the archive's own links come last. One with more than most
// entries (0: maxArchiveEntries) is errBadArchive too.
func unpackTree(ctx context.Context, r io.Reader, dir, at string, roots []string, most int) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	u := &unpacker{root: root, files: make(chan unpackFile, unpackWorkers), fail: cancel, buf: make([]byte, archiveBuffer)}
	for range unpackWorkers {
		u.workers.Go(u.work)
	}
	links, err := u.read(ctx, tar.NewReader(r), at, roots, tally{most: most})
	u.leave()
	close(u.files)
	u.workers.Wait()
	if err := cmp.Or(context.Cause(ctx), err); err != nil {
		return err
	}
	for _, h := range links {
		d, err := u.parent(h.Name)
		if err != nil {
			return err
		}
		if d == nil {
			continue
		}
		if err := d.Symlink(h.Linkname, path.Base(h.Name)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	u.leave()
	for _, h := range slices.Backward(u.made) {
		if err := root.Chmod(h.Name, os.FileMode(h.Mode)); err != nil {
			return err
		}
	}
	return nil
}

// read makes the archive's directories and has its files written, and returns its links.
func (u *unpacker) read(ctx context.Context, r *tar.Reader, at string, roots []string, count tally) (links []*tar.Header, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return links, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadArchive, err)
		}
		if !count.add(h) {
			return nil, fmt.Errorf("%w: it has too many entries", errBadArchive)
		}
		if h.Typeflag == tar.TypeDir {
			h.Name = strings.TrimSuffix(h.Name, "/")
		}
		if err := checkEntry(h, at, roots); err != nil {
			return nil, err
		}
		switch h.Typeflag {
		case tar.TypeSymlink:
			links = append(links, h)
		case tar.TypeDir:
			err = u.mkdir(h)
		default:
			err = u.file(h, r)
		}
		if err != nil {
			return nil, err
		}
	}
}

func checkEntry(h *tar.Header, at string, roots []string) error {
	switch {
	case h.Name == "." || path.Clean(h.Name) != h.Name || !filepath.IsLocal(h.Name) || strings.ContainsRune(h.Name, 0):
		return fmt.Errorf("%w: it has the name %q", errBadArchive, h.Name)
	case slices.Contains(strings.Split(h.Name, "/"), ".git"):
		return fmt.Errorf("%w: it has Git's own files", errBadArchive)
	case h.Mode&^0o777 != 0:
		return fmt.Errorf("%w: %q has mode %o", errBadArchive, h.Name, h.Mode)
	}
	switch h.Typeflag {
	case tar.TypeDir, tar.TypeReg:
		return nil
	case tar.TypeSymlink:
		if linkStays(at, h.Name, h.Linkname, roots) {
			return nil
		}
		return fmt.Errorf("%w: %q links out of the run's directories", errBadArchive, h.Name)
	}
	return fmt.Errorf("%w: %q is neither a file, a directory nor a link", errBadArchive, h.Name)
}

// A cache is tens of thousands of small files, and making them is most of the time: several are written at
// once, each read whole first unless it is over unpackSmall.
const (
	unpackWorkers = 8
	unpackSmall   = 256 << 10
)

type unpackFile struct {
	in   *openDir
	h    *tar.Header
	data []byte
}

// openDir is a directory that files are being written in: closed once the last is.
type openDir struct {
	*os.Root
	uses atomic.Int32
}

func (d *openDir) done() {
	if d.uses.Add(-1) == 0 {
		_ = d.Close()
	}
}

type unpacker struct {
	root    *os.Root
	files   chan unpackFile
	workers sync.WaitGroup
	fail    context.CancelCauseFunc
	buf     []byte
	made    []*tar.Header // the directories it made, whose modes come last: one may be read-only

	// The directory of the entry before, open: a tree's files follow each other. in is nil with at set for
	// one that nothing is to be written in.
	at string
	in *openDir
}

func (u *unpacker) work() {
	for f := range u.files {
		if err := writeUnpacked(f.in.Root, f.h, bytes.NewReader(f.data), nil); err != nil {
			u.fail(err)
		}
		f.in.done()
	}
}

func (u *unpacker) leave() {
	if u.in != nil {
		u.in.done()
	}
	u.in, u.at = nil, ""
}

// parent is name's directory, made if it is missing; nil when there is something else in its place or on the way to
// it, a link above all.
func (u *unpacker) parent(name string) (*openDir, error) {
	dir := path.Dir(name)
	if dir == u.at {
		return u.in, nil
	}
	u.leave()
	d, err := u.root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	if dir != "." {
		for part := range strings.SplitSeq(dir, "/") {
			next, err := enter(d, part)
			_ = d.Close()
			if err != nil {
				return nil, err
			}
			if next == nil {
				u.at = dir
				return nil, nil
			}
			d = next
		}
	}
	u.at, u.in = dir, &openDir{Root: d}
	u.in.uses.Add(1)
	return u.in, nil
}

// enter is the directory name of d, made if it is missing, or nil for anything else there.
func enter(d *os.Root, name string) (*os.Root, error) {
	fi, err := d.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if err := d.Mkdir(name, 0o755); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, nil
	}
	return d.OpenRoot(name)
}

func (u *unpacker) mkdir(h *tar.Header) error {
	d, err := u.parent(h.Name)
	if err != nil || d == nil {
		return err
	}
	err = d.Mkdir(path.Base(h.Name), 0o700)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err == nil {
		u.made = append(u.made, h)
	}
	return err
}

func (u *unpacker) file(h *tar.Header, r io.Reader) error {
	d, err := u.parent(h.Name)
	if err != nil || d == nil {
		return err
	}
	if h.Size > unpackSmall {
		return writeUnpacked(d.Root, h, r, u.buf)
	}
	f := unpackFile{in: d, h: h, data: make([]byte, h.Size)}
	if _, err := io.ReadFull(r, f.data); err != nil {
		return fmt.Errorf("%w: %v", errBadArchive, err)
	}
	d.uses.Add(1)
	u.files <- f
	return nil
}

func writeUnpacked(d *os.Root, h *tar.Header, r io.Reader, buf []byte) error {
	name := path.Base(h.Name)
	f, err := d.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(struct{ io.Writer }{f}, r, buf)
	if err == nil {
		err = f.Chmod(os.FileMode(h.Mode))
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return d.Chtimes(name, h.ModTime, h.ModTime)
}

// moveTree moves what is in from into to, both directories on one filesystem and neither a link, and leaves what
// to has already.
func moveTree(from, to string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		src, dst := filepath.Join(from, e.Name()), filepath.Join(to, e.Name())
		there, err := os.Lstat(dst)
		if err == nil {
			if there.IsDir() && e.IsDir() {
				if err := moveTree(src, dst); err != nil {
					return err
				}
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !e.IsDir() {
			if err := os.Rename(src, dst); err != nil {
				return err
			}
			continue
		}
		// A directory that moves is written to (its ".."), and a read-only one refuses.
		fi, err := e.Info()
		if err != nil {
			return err
		}
		if err := errors.Join(os.Chmod(src, fi.Mode().Perm()|0o300), os.Rename(src, dst)); err != nil {
			return err
		}
		if err := os.Chmod(dst, fi.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

// removeTree is os.RemoveAll for a tree that may have directories without their owner's write permission.
func removeTree(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !fi.IsDir() {
		return errors.Join(err, os.Remove(p))
	}
	return removeRunDir(p)
}
