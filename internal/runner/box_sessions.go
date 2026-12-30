package runner

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// Burst devboxes' session files (deploy/devbox/README.md, Session uploads). A devbox sends its agents'
// session files to the server, and a permanent host writes them here, among its own sessions, as it does
// those of its run containers (CopyTranscripts), within the same limits. The box says only a file's kind
// and its name within that kind; where it goes is decided here, always in directories named for the box
// (TranscriptPrefix of its id).

const (
	// MaxBoxSessionFile and MaxBoxSessionBytes are the largest session file taken from a devbox and the
	// most taken from one in all: a copy's limits.
	MaxBoxSessionFile  = maxTranscriptFile
	MaxBoxSessionBytes = maxTranscriptCopy
	// MaxBoxSessionFiles is the most session files taken from one devbox.
	MaxBoxSessionFiles = 4096
	// BoxDeviceFile is the per-box marker file written beside a burst devbox's relayed session
	// files (in its intelligence-run-<boxID> directory, or intelligence-run-<boxID>-<sessionID>
	// for Antigravity) holding the originating devbox hostname so PDW preserves its device tag.
	BoxDeviceFile = ".intelligence-device"
)

var boxHostNameRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// boxSessionDirs are the directories that a box's directory is made in, for the kinds whose files keep
// their place below it.
var boxSessionDirs = map[string]string{"claude": ".claude/projects", "codex": ".codex/sessions", "pi": ".pi/agent/sessions"}

var errBoxSessionName = errors.New("not the name of an agent session file")

// BoxSessionPath is where, under a host's transcript directory, the file name of kind from devbox boxID
// goes. It refuses anything that is not a session file's name. No two names of a box have the same place.
//
//   - claude: a .jsonl file below .claude/projects, less Claude Code's journal and tool results;
//   - codex: a rollout's exact file name, live or archived, filed by its day;
//   - pi: a .jsonl file below .pi/agent/sessions;
//   - antigravity: a session's id (its full transcript).
func BoxSessionPath(boxID, kind, name string) (string, error) {
	if !runIDRE.MatchString(boxID) {
		return "", errors.New("a devbox's session file needs the box's id")
	}
	if kind == "antigravity" {
		if !runIDRE.MatchString(name) {
			return "", errBoxSessionName
		}
		return AntigravityTranscriptPath(boxID, name), nil
	}
	dir, ok := boxSessionDirs[kind]
	if !ok || !plainPath(name) || !strings.HasSuffix(name, ".jsonl") {
		return "", errBoxSessionName
	}
	switch kind {
	case "claude":
		parts := strings.Split(name, "/")
		if parts[len(parts)-1] == "journal.jsonl" {
			return "", errBoxSessionName
		}
		for _, p := range parts[:len(parts)-1] {
			if p == "tool-results" {
				return "", errBoxSessionName
			}
		}
	case "codex":
		day := codexRolloutDay(name)
		if day == "" {
			return "", errBoxSessionName
		}
		name = path.Join(day, name)
	}
	return path.Join(dir, TranscriptPrefix(boxID), name), nil
}

// plainPath says whether p is a relative path that stays below where it starts, of names any file
// system takes, with nothing in it that a terminal or a log would act on.
func plainPath(p string) bool {
	if !fs.ValidPath(p) || p == "." || len(p) > 1024 || !utf8.ValidString(p) || strings.ContainsRune(p, '\\') ||
		strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if len(part) > 255 {
			return false
		}
	}
	return true
}

// ErrLinked is a path with a link, or anything else that is no directory, where one must be.
var ErrLinked = errors.New("something that is not a directory is in the way")

// OpenDir opens dir below root one name at a time, following no link: an os.Root alone follows those
// that stay inside it. With create, it makes what is missing, for the user alone and on disk.
func OpenDir(root *os.Root, dir string, create bool) (*os.Root, error) {
	at, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(path.Clean(dir), "/") {
		next, err := openChild(at, name, create)
		_ = at.Close()
		if err != nil {
			return nil, err
		}
		at = next
	}
	return at, nil
}

func openChild(at *os.Root, name string, create bool) (*os.Root, error) {
	st, err := at.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := at.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if err := syncIn(at, "."); err != nil {
			return nil, err
		}
		st, err = at.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, ErrLinked
	}
	next, err := at.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// a link may have taken its place since
	if now, err := next.Stat("."); err != nil || !os.SameFile(st, now) {
		_ = next.Close()
		return nil, errors.Join(ErrLinked, err)
	}
	return next, nil
}

// boxSessionRootDir is the per-box (or per-Antigravity-session) directory under dest where
// BoxDeviceFile lives alongside the box's relayed session files.
func boxSessionRootDir(boxID, kind, name string) (string, error) {
	if !runIDRE.MatchString(boxID) {
		return "", errors.New("a devbox's session file needs the box's id")
	}
	if kind == "antigravity" {
		if !runIDRE.MatchString(name) {
			return "", errBoxSessionName
		}
		return path.Join(AntigravityTranscriptRoot, AntigravitySessionDir(boxID, name)), nil
	}
	dir, ok := boxSessionDirs[kind]
	if !ok {
		return "", errBoxSessionName
	}
	return path.Join(dir, TranscriptPrefix(boxID)), nil
}

// SaveBoxSession writes a session file of devbox boxID, size bytes with SHA-256 sum that open reads,
// into the transcript directory dest, and returns once it is on disk. A longer file already there
// stays, also when it comes while this one is read, and the same one is not read again. It follows no
// link below dest, and publishes nothing that did not arrive whole.
func SaveBoxSession(dest, boxID, kind, name string, size int64, sum string, open func() (io.ReadCloser, error)) error {
	return SaveBoxSessionHost(dest, boxID, "", kind, name, size, sum, open)
}

// SaveBoxSessionHost is SaveBoxSession that also records hostName (the originating burst devbox's
// hostname, e.g. devbox-20261230-abc123) in BoxDeviceFile under the box's session directory when non-empty.
func SaveBoxSessionHost(dest, boxID, hostName, kind, name string, size int64, sum string, open func() (io.ReadCloser, error)) error {
	if hostName != "" && !boxHostNameRE.MatchString(hostName) {
		return fmt.Errorf("invalid devbox host name %q", hostName)
	}
	to, err := BoxSessionPath(boxID, kind, name)
	if err != nil {
		return err
	}
	if size <= 0 || size > MaxBoxSessionFile {
		return errors.New("the session file is empty or over the size limit")
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if hostName != "" {
		boxDir, err := boxSessionRootDir(boxID, kind, name)
		if err != nil {
			return err
		}
		bdir, err := OpenDir(root, boxDir, true)
		if err != nil {
			return err
		}
		werr := writeBoxDevice(bdir, hostName)
		_ = bdir.Close()
		if werr != nil {
			return werr
		}
	}
	dir, err := OpenDir(root, path.Dir(to), true)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	file := path.Base(to)
	if has, err := hasSession(dir, file, size, sum); err != nil || has {
		return err
	}
	in, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	var b [8]byte
	_, _ = rand.Read(b[:])
	staged := ".session-" + hex.EncodeToString(b[:])
	defer func() { _ = dir.Remove(staged) }()
	if _, _, err := writeInRoot(dir, ".", staged, &wholeReader{in: in, left: size, h: sha256.New(), sum: sum}, size); err != nil {
		return err
	}
	if err := syncIn(dir, staged); err != nil {
		return err
	}
	// The directory's lock makes the comparison and the rename one step, for other processes too.
	lock, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	if has, err := hasSession(dir, file, size, sum); err != nil || has {
		return err
	}
	if err := dir.Rename(staged, file); err != nil {
		return err
	}
	return syncIn(dir, ".")
}

// writeBoxDevice atomically writes hostName+"\n" to BoxDeviceFile in dir (mode 0600), refusing any
// symlink or non-regular entry already at that name.
func writeBoxDevice(dir *os.Root, hostName string) error {
	want := hostName + "\n"
	sum := sha256.Sum256([]byte(want))
	hexSum := hex.EncodeToString(sum[:])
	if st, err := dir.Lstat(BoxDeviceFile); err == nil {
		if !st.Mode().IsRegular() {
			return errors.New("something that is not a file has the device marker's place")
		}
		if st.Size() == int64(len(want)) && sameInRoot(dir, BoxDeviceFile, st.Size(), hexSum) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	staged := ".device-" + hex.EncodeToString(b[:])
	defer func() { _ = dir.Remove(staged) }()
	if _, _, err := writeInRoot(dir, ".", staged, strings.NewReader(want), int64(len(want))); err != nil {
		return err
	}
	if err := syncIn(dir, staged); err != nil {
		return err
	}
	if st, err := dir.Lstat(BoxDeviceFile); err == nil && !st.Mode().IsRegular() {
		return errors.New("something that is not a file has the device marker's place")
	}
	if err := dir.Rename(staged, BoxDeviceFile); err != nil {
		return err
	}
	return syncIn(dir, ".")
}

// hasSession says whether dir's file is longer than size, or is that very one; if so, it is on disk.
func hasSession(dir *os.Root, file string, size int64, sum string) (bool, error) {
	st, err := dir.Lstat(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !st.Mode().IsRegular():
		return false, errors.New("something that is not a file has the session file's place")
	case st.Size() < size || st.Size() == size && !sameInRoot(dir, file, size, sum):
		return false, nil
	}
	return true, errors.Join(syncIn(dir, file), syncIn(dir, "."))
}

// syncIn has name in dir on disk: its last other copy goes once this host says that it has it.
func syncIn(dir *os.Root, name string) error {
	f, err := dir.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// wholeReader reads left bytes of in and fails with the last of them unless all have SHA-256 sum, so a
// damaged file is never renamed into place.
type wholeReader struct {
	in   io.Reader
	left int64
	h    hash.Hash
	sum  string
}

func (r *wholeReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.in.Read(p)
	r.h.Write(p[:n])
	r.left -= int64(n)
	if r.left == 0 {
		if got := hex.EncodeToString(r.h.Sum(nil)); got != r.sum {
			return n, fmt.Errorf("the session file arrived damaged")
		}
	}
	return n, err
}
