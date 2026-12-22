package runner

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// Antigravity transcripts (README, Run containers, Agent transcripts). agy keeps one session per
// directory, ~/.gemini/antigravity-cli/brain/<session UUID>/, and its only authoritative stream is
// .system_generated/logs/transcript_full.jsonl in it (transcript.jsonl beside it truncates, chunks/
// holds fragments). Beside brain/ are agy's credential, settings, summaries database and
// annotations, none of which leave the container.
//
// The host copies each full transcript to a root of its own, AntigravityTranscriptRoot under its
// transcript directory, never into the host's own ~/.gemini (which its own agy reads as its
// sessions): one directory per session, intelligence-run-<run>-<session UUID>, holding the same
// .system_generated/logs/transcript_full.jsonl, so a reader that takes one session directory per
// session under a root (the layout of agy's brain/) reads it, and the name says which run and
// session it is. The container is the guest's: the copy opens every directory on the way, the
// container's home included, without following a symlink, takes only a regular file with one link,
// and reads only names that are exactly a lower-case UUID, so neither a symlink, a hard link, a
// FIFO nor a crafted name takes anything else out.

// AntigravityTranscriptRoot is where, under the host's transcript directory, the copies of a run's
// Antigravity sessions go.
const AntigravityTranscriptRoot = ".intelligence/antigravity-sessions"

// antigravityTranscriptName is the full transcript's name in a session's .system_generated/logs.
const antigravityTranscriptName = "transcript_full.jsonl"

// antigravityBrain is the way from HOME to agy's session directories.
var antigravityBrain = []string{".gemini", "antigravity-cli", "brain"}

// maxAntigravitySessions bounds the sessions one copy takes (the first by id).
const maxAntigravitySessions = 1024

// transcriptLimits are a copy's limits: the largest file, the bytes left for the copy, and the
// most Antigravity sessions it takes.
type transcriptLimits struct {
	file, copy int64
	sessions   int
	// keepLonger keeps the run's earlier copy of a session whose file is now shorter: a removal's
	// copies, since a container's stop can cut a file short.
	keepLonger bool
}

var defaultTranscriptLimits = transcriptLimits{file: maxTranscriptFile, copy: maxTranscriptCopy, sessions: maxAntigravitySessions}

// AntigravitySessionDir names the host's copy of a run's session among the root's directories.
func AntigravitySessionDir(runID, sessionID string) string {
	return TranscriptPrefix(runID) + "-" + sessionID
}

// AntigravityTranscriptPath is where, relative to the host's transcript directory, the copy of a
// run's session's full transcript is.
func AntigravityTranscriptPath(runID, sessionID string) string {
	return path.Join(AntigravityTranscriptRoot, AntigravitySessionDir(runID, sessionID), ".system_generated", "logs", antigravityTranscriptName)
}

// refused is an open that met a symlink, a non-directory or nothing: a path to leave out.
func refused(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.EMLINK) // FreeBSD's answer to O_NOFOLLOW on a symlink
}

// openat opens name in the directory dirfd with flags, never following a symlink at name.
func openat(dirfd int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func openDirAt(dirfd int, name string) (int, error) {
	return openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY)
}

// openAntigravityBrain opens home's .gemini/antigravity-cli/brain, home and each directory on the
// way without following a symlink. It answers -1 with no error when one is missing or not a
// directory.
func openAntigravityBrain(home string) (int, error) {
	fd, err := openHomeDir(home, antigravityBrain)
	if err != nil {
		return -1, fmt.Errorf("opening the Antigravity session directory: %w", err)
	}
	return fd, nil
}

// openHomeDir opens the directory way leads to under home, home and each directory on the way
// without following a symlink. It answers -1 with no error when one is missing or not a directory.
func openHomeDir(home string, way []string) (int, error) {
	parent, err := unix.Open(filepath.Dir(home), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if refused(err) {
		return -1, nil
	}
	if err != nil {
		return -1, err
	}
	fd := parent
	for _, name := range append([]string{filepath.Base(home)}, way...) {
		next, err := openDirAt(fd, name)
		_ = unix.Close(fd)
		if refused(err) {
			return -1, nil
		}
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// antigravitySessions lists the names in the brain directory that are exactly a lower-case UUID,
// in order, at most limit of them.
func antigravitySessions(brain *os.File, limit int) ([]string, error) {
	var ids []string
	for {
		names, err := brain.Readdirnames(512)
		for _, n := range names {
			if runIDRE.MatchString(n) {
				ids = append(ids, n)
			}
		}
		if errors.Is(err, io.EOF) || (err == nil && len(names) == 0) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

// openAntigravityTranscript opens session id's full transcript in brain, following no symlink, and
// answers its size: nil with no error when it has none, or it is not a regular file with a single link.
func openAntigravityTranscript(brain int, id string) (*os.File, int64, error) {
	fd := brain
	for _, name := range []string{id, ".system_generated", "logs"} {
		next, err := openDirAt(fd, name)
		if fd != brain {
			_ = unix.Close(fd)
		}
		if refused(err) {
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, err
		}
		fd = next
	}
	f, size, err := openRegularAt(fd, antigravityTranscriptName)
	_ = unix.Close(fd)
	return f, size, err
}

// openRegularAt opens name in the directory dirfd, following no symlink, and answers its size: nil
// with no error when it is missing, or not a regular file with a single link.
func openRegularAt(dirfd int, name string) (*os.File, int64, error) {
	// O_NONBLOCK: a FIFO in the file's place opens at once (and is left out) rather than waiting.
	file, err := openat(dirfd, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if refused(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	f := os.NewFile(uintptr(file), name)
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	sys, _ := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || sys == nil || sys.Nlink != 1 {
		_ = f.Close()
		return nil, 0, nil
	}
	return f, st.Size(), nil
}

// copyAntigravityTranscripts copies the full transcript of each of home's Antigravity sessions to
// its run's own session directory under dest's AntigravityTranscriptRoot, within lim, and returns
// what it copied, in session order. It writes dest only through an os.Root, in directories and a
// file only the host's user can read.
func copyAntigravityTranscripts(home, dest, runID string, lim transcriptLimits) ([]TranscriptFile, error) {
	if !runIDRE.MatchString(runID) {
		return nil, errors.New("copying transcripts needs the run's id")
	}
	fd, err := openAntigravityBrain(home)
	if err != nil || fd < 0 {
		return nil, err
	}
	brain := os.NewFile(uintptr(fd), "brain")
	defer func() { _ = brain.Close() }()
	ids, err := antigravitySessions(brain, lim.sessions)
	if err != nil {
		return nil, fmt.Errorf("listing the Antigravity sessions: %w", err)
	}
	var root *os.Root
	defer func() {
		if root != nil {
			_ = root.Close()
		}
	}()
	var out []TranscriptFile
	var errs []error
	var shorter int
	room := lim.copy
	for _, id := range ids {
		in, size, err := openAntigravityTranscript(int(brain.Fd()), id)
		if err != nil {
			errs = append(errs, fmt.Errorf("antigravity session %s: %w", id, err))
			continue
		}
		if in == nil {
			continue
		}
		if size > lim.file || size > room {
			_ = in.Close()
			continue
		}
		if root == nil {
			if root, err = os.OpenRoot(dest); err != nil {
				_ = in.Close()
				return out, errors.Join(append(errs, err)...)
			}
		}
		to := AntigravityTranscriptPath(runID, id)
		if old, err := root.Lstat(to); err == nil && lim.keepLonger && old.Mode().IsRegular() && old.Size() > size {
			_ = in.Close()
			shorter++
			continue
		}
		n, sha, err := writeInRoot(root, AntigravityTranscriptRoot, to, in, size)
		_ = in.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("antigravity session %s: %w", id, err))
			continue
		}
		room -= n
		out = append(out, TranscriptFile{Provider: "antigravity", SessionID: id, Path: to, Bytes: n, SHA256: sha})
	}
	if shorter > 0 {
		errs = append(errs, fmt.Errorf("%d Antigravity transcript(s) left out: shorter than the run's earlier copy, which is kept", shorter))
	}
	return out, errors.Join(errs...)
}

// writeInRoot writes size bytes of in to name in root, through a temporary file renamed into place,
// making name's directories from top down the host user's alone (top is one of them). Fewer than
// size bytes read is an error, and nothing is renamed: the file at name stays as it was.
func writeInRoot(root *os.Root, top, name string, in io.Reader, size int64) (int64, string, error) {
	dir := path.Dir(name)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return 0, "", err
	}
	for d := dir; d != path.Dir(top) && d != "."; d = path.Dir(d) {
		if err := root.Chmod(d, 0o700); err != nil {
			return 0, "", err
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	tmp := path.Join(dir, ".copy-"+hex.EncodeToString(b[:]))
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = root.Remove(tmp) }()
	h := sha256.New()
	// A session still being written may grow while it is read: take what was there at Stat.
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, size))
	if err == nil && n != size {
		// Cut short while it was read: never published, the file at name (if any) kept.
		err = fmt.Errorf("read %d of its %d bytes: left out", n, size)
	}
	if err == nil {
		err = out.Chmod(0o600)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, "", err
	}
	if err := root.Rename(tmp, name); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}
