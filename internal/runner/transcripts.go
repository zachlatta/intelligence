package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Agent transcripts (README, Run containers). A run's agents run in its container's own Paseo
// daemon, with HOME in the run's work directory, so the session files their CLIs write (Claude
// Code's ~/.claude/projects, Codex's ~/.codex/sessions and, once archived, ~/.codex/archived_sessions
// (see codex_archived_transcripts.go), agy's full transcripts: see antigravity_transcripts.go) are
// in the container's home, which the host removes with the
// container. CopyTranscripts copies them into the host's own session directories,
// where the host's agent session ingest reads every other agent's, under names that keep each run
// apart. The host copies at each checkpoint, before it stops the container for its removal, and
// once more when it has stopped (its agents write their last as it does), before the home goes. It
// reports what it copied to the server, which keeps it in run_agent_transcripts.

// TranscriptFile is one agent session file copied out of a run's container.
type TranscriptFile struct {
	Provider  string `json:"provider"`  // claude, codex or antigravity
	SessionID string `json:"sessionId"` // the file's name without .jsonl (for Codex, rollout-<time>-<UUID>: the server reads the UUID; for Antigravity, its session directory's UUID)
	Path      string `json:"path"`      // where it is, relative to the host's transcript directory
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}

// Limits on what one copy takes out of a container: a session file over maxTranscriptFile is left
// out, and the copy stops at maxTranscriptCopy in all.
const (
	maxTranscriptFile = 256 << 20
	maxTranscriptCopy = 1 << 30
)

// transcriptSources are where each provider's CLI keeps its session files under HOME.
var transcriptSources = []struct{ provider, dir string }{
	{"claude", ".claude/projects"},
	{"codex", ".codex/sessions"},
}

// TranscriptPrefix names a run's directories among the host's own sessions.
func TranscriptPrefix(runID string) string { return "intelligence-run-" + runID }

// transcriptDest is where rel (a session file under a provider's directory in the container) goes
// under the host's transcript directory. A Claude Code project directory is named for its working
// directory (-work-app); the run's copy is intelligence-run-<run>-work-app, a project of its own.
func transcriptDest(provider, dir, runID, rel string) string {
	if provider == "claude" {
		project, rest, _ := strings.Cut(rel, "/")
		return path.Join(dir, TranscriptPrefix(runID)+"-"+strings.TrimLeft(project, "-"), rest)
	}
	return path.Join(dir, TranscriptPrefix(runID), rel)
}

// CopyTranscripts copies the agent session files under home (a run container's HOME, on the host)
// into dest, and returns what it copied, in order. It reads home through an os.Root and copies only
// regular .jsonl files, so a symlink an agent left cannot take a host file out. A missing home or
// provider directory copies nothing.
func CopyTranscripts(home, dest, runID string) ([]TranscriptFile, error) {
	return copyTranscriptsWith(home, dest, runID, defaultTranscriptLimits)
}

// copyTranscriptsWith is CopyTranscripts within lim: no file over lim.file, lim.copy in all.
func copyTranscriptsWith(home, dest, runID string, lim transcriptLimits) ([]TranscriptFile, error) {
	if !runIDRE.MatchString(runID) {
		return nil, errors.New("copying transcripts needs the run's id")
	}
	root, err := os.OpenRoot(home)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	var out []TranscriptFile
	var total int64
	var errs []error
	var shorter int
	live := map[string]bool{} // the names of the live Codex rollouts, which archived ones must not overwrite
	for _, src := range transcriptSources {
		err := fs.WalkDir(root.FS(), src.dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) && p == src.dir {
					return fs.SkipDir
				}
				errs = append(errs, err)
				return nil
			}
			if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			if src.provider == "codex" {
				live[d.Name()] = true
			}
			rel := strings.TrimPrefix(p, src.dir+"/")
			to := transcriptDest(src.provider, src.dir, runID, rel)
			f, err := copyTranscript(root, p, filepath.Join(dest, filepath.FromSlash(to)), lim.file, lim.copy-total, lim.keepLonger)
			if errors.Is(err, errShorter) {
				shorter++
				return nil
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", p, err))
				return nil
			}
			if f.Bytes < 0 {
				return nil // over a limit: left out
			}
			total += f.Bytes
			f.Provider, f.SessionID, f.Path = src.provider, strings.TrimSuffix(d.Name(), ".jsonl"), to
			out = append(out, f)
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	if shorter > 0 {
		errs = append(errs, fmt.Errorf("%d transcript(s) left out: shorter than the run's earlier copy, which is kept", shorter))
	}
	lim.copy -= total
	arc, err := copyCodexArchived(home, dest, runID, live, lim)
	out = append(out, arc...)
	errs = append(errs, err)
	for _, f := range arc {
		lim.copy -= f.Bytes
	}
	agy, err := copyAntigravityTranscripts(home, dest, runID, lim)
	out = append(out, agy...)
	errs = append(errs, err)
	return out, errors.Join(errs...)
}

// errShorter is a session file shorter than the run's earlier copy of it, which is kept.
var errShorter = errors.New("shorter than the run's earlier copy")

// copyTranscript copies name (in root) to to, through a temporary file renamed into place. It
// leaves out (Bytes -1) a file over maxFile or room, and, with keepLonger, one shorter than the
// copy at to (errShorter) or cut short while it was read.
func copyTranscript(root *os.Root, name, to string, maxFile, room int64, keepLonger bool) (TranscriptFile, error) {
	in, err := root.Open(name)
	if err != nil {
		return TranscriptFile{}, err
	}
	defer func() { _ = in.Close() }()
	st, err := in.Stat()
	if err != nil {
		return TranscriptFile{}, err
	}
	if !st.Mode().IsRegular() {
		return TranscriptFile{Bytes: -1}, nil
	}
	if st.Size() > maxFile || st.Size() > room {
		return TranscriptFile{Bytes: -1}, nil
	}
	if old, err := os.Lstat(to); err == nil && keepLonger && old.Mode().IsRegular() && old.Size() > st.Size() {
		return TranscriptFile{}, errShorter
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return TranscriptFile{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(to), ".copy-*")
	if err != nil {
		return TranscriptFile{}, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	// A session still being written may grow while it is read: take what was there at Stat.
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(in, st.Size()))
	if err == nil && keepLonger && n != st.Size() {
		err = fmt.Errorf("read %d of its %d bytes: left out", n, st.Size())
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return TranscriptFile{}, err
	}
	if err := os.Rename(tmp.Name(), to); err != nil {
		return TranscriptFile{}, err
	}
	return TranscriptFile{Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// mergeTranscripts is what a removal reports after another copy: copied, and those of earlier
// whose path copied lacks (the session was gone or left out by then) while the host's copy is
// still the one the receipt describes.
func mergeTranscripts(dest string, earlier, copied []TranscriptFile) []TranscriptFile {
	have := map[string]bool{}
	for _, f := range copied {
		have[f.Path] = true
	}
	out := slices.Clone(copied)
	for _, f := range earlier {
		if !have[f.Path] && holdsTranscript(dest, f) {
			have[f.Path] = true
			out = append(out, f)
		}
	}
	return out
}

// holdsTranscript says whether dest's file at f.Path is a regular one of f's size and SHA-256.
func holdsTranscript(dest string, f TranscriptFile) bool {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	return sameInRoot(root, f.Path, f.Bytes, f.SHA256)
}

// sameInRoot says whether root's file at name is a regular one of size bytes with SHA-256 sum.
func sameInRoot(root *os.Root, name string, size int64, sum string) bool {
	in, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer func() { _ = in.Close() }()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(in, size))
	return err == nil && n == size && hex.EncodeToString(h.Sum(nil)) == sum
}
