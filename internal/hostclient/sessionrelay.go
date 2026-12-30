package hostclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// A burst devbox's side of the session relay (internal/devbox/sessionrelay.go, deploy/devbox/README.md):
// while it has no PDW key, it sends its agents' session files to the server with its own host key, every
// few minutes and once more at its teardown, and a permanent host collects them (sessioncollect.go).

// SessionFile is one agent session file of a devbox: Path is its name within its kind
// (runner.BoxSessionPath).
type SessionFile struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// What the server says of a file that a devbox offers.
const (
	SessionWanted  = "wanted"  // send it
	SessionHeld    = "held"    // the server has it, and no permanent host does yet
	SessionSaved   = "saved"   // a permanent host has it on disk
	SessionRefused = "refused" // over a limit, not a session file's name, or without its sum
)

// SessionList is what a devbox says it has. A file that it cannot send, now or ever, has no sum.
type SessionList struct {
	Files  []ListedFile `json:"files"`
	Others int          `json:"others,omitempty"` // how many more there are that it cannot name
	Never  int          `json:"never,omitempty"`  // how many of Others no try can save
	// Counted is how many it counted itself just before it looked (sessionFiles): a later count over that is
	// of files that this list lacks.
	Counted int   `json:"counted,omitempty"`
	AgeMS   int64 `json:"ageMs,omitempty"` // how long ago it looked
}

// ListedFile is one of a SessionList. Never: no try can save it as it is.
type ListedFile struct {
	SessionFile
	Never bool `json:"never,omitempty"`
}

// SessionOffer answers a devbox's list, in its order. On is false when the server relays none.
type SessionOffer struct {
	On     bool     `json:"on"`
	States []string `json:"states"`
	// Waiting is how many copies of the box's are held, of files that it no longer has too.
	Waiting int `json:"waiting,omitempty"`
}

// SessionFileHeader describes the file that a devbox sends, as a query: its name stays out of the address,
// which proxies log.
const SessionFileHeader = "X-Session-File"

func (f SessionFile) Header() string {
	return url.Values{"kind": {f.Kind}, "path": {f.Path}, "bytes": {strconv.FormatInt(f.Bytes, 10)}, "sha256": {f.SHA256}}.Encode()
}

func ParseSessionFile(header string) (f SessionFile, err error) {
	q, err := url.ParseQuery(header)
	if err != nil {
		return f, err
	}
	f = SessionFile{Kind: q.Get("kind"), Path: q.Get("path"), SHA256: q.Get("sha256")}
	f.Bytes, err = strconv.ParseInt(q.Get("bytes"), 10, 64)
	return f, err
}

// SessionRelay sends a devbox's session files to the server.
type SessionRelay struct {
	Home  string
	Link  *HandoverLink
	Every time.Duration // between two passes; default 5 minutes
	Poll  time.Duration // between two looks at what is saved, at the end; default 2 seconds
	Logf  func(format string, args ...any)

	mu   sync.Mutex
	stop context.CancelFunc // ends the pass under way

	passing sync.Mutex
	known   map[string]knownFile // sums of files by their place, so an unchanged one is not read again
}

type knownFile struct {
	size  int64
	mtime time.Time
	sum   string
}

// boxFile is a session file and where to read it: name in root.
type boxFile struct {
	SessionFile
	root *os.Root
	name string
}

// boxFiles is what a look at the box found: the files to send, oldest first, and how many are empty.
// leftOut can never be sent (over a limit, a link where a directory must be), and failed could not be read
// this time; unsent are those of both with a name.
type boxFiles struct {
	files                  []boxFile
	unsent                 []ListedFile
	empty, leftOut, failed int
	counted                int       // of all, by sessionFiles, just before
	at                     time.Time // when it began to look
	close                  func()
}

// unread counts a file or directory that err kept from being read: for good if err says that it is no file
// of the kind (never), else until the next look.
func (b *boxFiles) unread(err error) (never bool) {
	if errors.Is(err, runner.ErrLinked) || errors.Is(err, errNoSessionFile) || errors.Is(err, errSessionTooLarge) || errors.Is(err, syscall.ELOOP) {
		b.leftOut++
		return true
	}
	b.failed++
	return false
}

func (b *boxFiles) list() SessionList {
	l := SessionList{Files: make([]ListedFile, 0, len(b.files)+len(b.unsent)), Others: b.leftOut + b.failed - len(b.unsent), Never: b.leftOut,
		Counted: b.counted, AgeMS: time.Since(b.at).Milliseconds()}
	for _, f := range b.files {
		l.Files = append(l.Files, ListedFile{SessionFile: f.SessionFile})
	}
	for _, f := range b.unsent {
		if f.Never {
			l.Never--
		}
		l.Files = append(l.Files, f)
	}
	return l
}

var (
	errNoSessionFile   = errors.New("not a regular file")
	errSessionTooLarge = errors.New("over the size limit")
)

// Run sends what is new until ctx ends.
func (r *SessionRelay) Run(ctx context.Context) {
	every := r.Every
	if every <= 0 {
		every = 5 * time.Minute
	}
	logf := r.Logf
	if logf == nil {
		logf = log.Printf
	}
	last := ""
	t := time.NewTimer(min(every, time.Minute))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		msg := ""
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			msg = err.Error()
		}
		if msg != "" && msg != last { // names no file
			logf("sending session files: %s", msg)
		}
		last = msg
		t.Reset(every)
	}
}

// begin ends any pass under way and starts another, which end ends.
func (r *SessionRelay) begin(ctx context.Context, preempt bool) (_ context.Context, end func()) {
	if preempt {
		r.mu.Lock()
		if r.stop != nil {
			r.stop()
		}
		r.mu.Unlock()
	}
	r.passing.Lock()
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.stop = cancel
	r.mu.Unlock()
	return ctx, func() { cancel(); r.passing.Unlock() }
}

// Pass sends every session file that the server lacks.
func (r *SessionRelay) Pass(ctx context.Context) error {
	ctx, end := r.begin(ctx, false)
	defer end()
	found, err := r.find(ctx)
	if err != nil {
		return err
	}
	defer found.close()
	_, _, err = r.send(ctx, found)
	if err == nil && found.failed > 0 {
		err = fmt.Errorf("%s could not be read", plural(found.failed, "session file"))
	}
	return err
}

// Final sends the last of the box's sessions and waits until a permanent host has every file, and every
// copy that the server holds of one the box no longer has. on is false when the server relays none. How
// many are saved is the server's to say, which goes on counting (relayed). It looks at the box afresh each
// time it asks: a file may come, or grow, while others wait.
func (r *SessionRelay) Final(ctx context.Context) (res SessionUploadResult, on bool) {
	ctx, end := r.begin(ctx, true)
	defer end()
	poll := r.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	fail := func(why string) (SessionUploadResult, bool) {
		return SessionUploadResult{Outcome: SessionsFailed, Detail: why}, true
	}
	var found boxFiles
	saved, refused, heard := 0, 0, false
	for {
		var err error
		if found, err = r.find(ctx); err != nil && ctx.Err() == nil {
			return fail("the box's session files could not be listed")
		}
		var offer SessionOffer
		sent := false
		if err == nil {
			offer, sent, err = r.send(ctx, found)
			found.close()
		}
		if err == nil || len(offer.States) > 0 {
			if !offer.On {
				return res, false
			}
			heard = true
			saved, refused = 0, 0
			for _, s := range offer.States[:len(found.files)] {
				switch s {
				case SessionSaved:
					saved++
				case SessionRefused:
					refused++
				}
			}
			if saved+refused == len(found.files) && offer.Waiting == 0 {
				break
			}
		}
		if sent && err == nil {
			continue // at once: the answer was from before they were sent
		}
		select {
		case <-ctx.Done():
			if !heard {
				return fail("the Intelligence server could not be reached")
			}
			return fail("some session files did not reach a permanent host in time")
		case <-time.After(poll):
		}
	}
	total := len(found.files) + found.leftOut + found.failed
	switch out := refused + found.leftOut; {
	case found.failed > 0:
		return fail("some session files could not be read")
	case out > 0:
		res, _ := fail("some session files are over a limit, behind a link or not named as one")
		res.LeftOut = out
		return res, true
	case total == 0 && found.empty == 0:
		return SessionUploadResult{Outcome: SessionsFailed, Detail: "no session files were found on the box", NoSessionFiles: true}, true
	case total == 0:
		return SessionUploadResult{Outcome: SessionsSent, Detail: "the box's session files are empty"}, true
	}
	return SessionUploadResult{Outcome: SessionsSent, Detail: plural(saved, "session file") + " saved on a permanent host"}, true
}

// send lists what was found to the server and sends the files that it wants. offer is the server's answer
// from before; sent says that some were sent since. One file that fails does not keep the others.
func (r *SessionRelay) send(ctx context.Context, found boxFiles) (offer SessionOffer, sent bool, _ error) {
	list := found.list()
	if err := r.Link.postJSON(ctx, "/api/devbox-sessions/offer", list, &offer); err != nil {
		return SessionOffer{}, false, err
	}
	if !offer.On {
		return offer, false, nil
	}
	if len(offer.States) != len(list.Files) {
		return SessionOffer{}, false, errors.New("the Intelligence server's answer does not fit the question")
	}
	var errs []error
	for i, f := range found.files {
		if offer.States[i] != SessionWanted {
			continue
		}
		err := r.store(ctx, f)
		var refused *ServerRefusal
		if errors.As(err, &refused) && refused.Status == http.StatusRequestEntityTooLarge {
			offer.States[i], err = SessionRefused, nil
		}
		if err != nil {
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		sent = true
	}
	return offer, sent, errors.Join(errs...)
}

func (r *SessionRelay) store(ctx context.Context, f boxFile) error {
	in, st, err := openSession(f.root, f.name)
	if err != nil {
		return errors.New("a session file could not be read")
	}
	defer in.Close()
	if st.Size() < f.Bytes {
		return errors.New("a session file is shorter than it was")
	}
	res, err := r.Link.call(ctx, http.MethodPut, "/api/devbox-sessions", "application/octet-stream",
		http.Header{SessionFileHeader: {f.Header()}}, io.LimitReader(in, f.Bytes), f.Bytes)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// postJSON sends in to path and reads the answer into out.
func (l *HandoverLink) postJSON(ctx context.Context, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := l.call(ctx, http.MethodPost, path, "application/json", nil, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out); err != nil {
		return errors.New("the Intelligence server's answer could not be read")
	}
	return nil
}

// openSession opens name in root if it is a regular file: no link is followed, at its name or on the way,
// and a FIFO does not hold it up.
func openSession(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	dir, err := runner.OpenDir(root, path.Dir(name), false)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	f, err := dir.OpenFile(path.Base(name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = errNoSessionFile
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// runExportRE is a V2 run's copy of an Antigravity session, on a devbox that runs containers.
var runExportRE = regexp.MustCompile(`^intelligence-run-[0-9a-f-]{36}-([0-9a-f-]{36})$`)

// sessionOf is what kind of session file p, below a devbox's home, is, and its name within that kind;
// kind is "" for any other file. They are the files that sessionFiles counts, and the run copies above.
func sessionOf(p string) (kind, name string) {
	base := path.Base(p)
	if rel, ok := strings.CutPrefix(p, ".claude/projects/"); ok {
		if strings.HasSuffix(base, ".jsonl") && base != "journal.jsonl" {
			return "claude", rel
		}
	} else if strings.HasPrefix(p, ".codex/") {
		if live := strings.TrimSuffix(base, ".zst"); strings.HasPrefix(live, "rollout-") && strings.HasSuffix(live, ".jsonl") {
			return "codex", live
		}
	} else if rel, ok := strings.CutPrefix(p, ".pi/agent/sessions/"); ok {
		if strings.HasSuffix(base, ".jsonl") {
			return "pi", rel
		}
	} else if dir, ok := strings.CutSuffix(p, "/.system_generated/logs/transcript_full.jsonl"); ok {
		if parent := path.Dir(dir); parent == ".gemini/antigravity-cli/brain" {
			return "antigravity", path.Base(dir)
		} else if m := runExportRE.FindStringSubmatch(path.Base(dir)); m != nil && parent == runner.AntigravityTranscriptRoot {
			return "antigravity", m[1]
		}
	}
	return "", ""
}

// find lists the box's session files with their sizes and sums as they are now. It follows no symlink.
func (r *SessionRelay) find(ctx context.Context) (boxFiles, error) {
	root, err := os.OpenRoot(r.Home)
	if err != nil {
		return boxFiles{}, errors.New("the home directory could not be opened")
	}
	out := boxFiles{at: time.Now(), close: func() { _ = root.Close() }}
	out.counted, _ = sessionFiles(r.Home)
	type candidate struct {
		boxFile
		mtime  time.Time
		packed bool
	}
	seen := map[[2]string]int{} // where each file's candidate is
	var cs []candidate
	for _, dir := range []string{".claude/projects", ".codex/sessions", ".codex/archived_sessions", ".pi/agent/sessions",
		".gemini/antigravity-cli/brain", runner.AntigravityTranscriptRoot} {
		at, err := runner.OpenDir(root, dir, false)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			out.unread(err)
			continue
		}
		// the walk's own error is always nil: each is counted as it is met
		_ = fs.WalkDir(at.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			p = path.Join(dir, p)
			if err != nil {
				out.unread(err) // one that has moved since it was listed too: the next look finds it
				return nil
			}
			if d.IsDir() {
				if d.Name() == "tool-results" && dir == ".claude/projects" {
					return fs.SkipDir
				}
				return nil
			}
			kind, name := sessionOf(p)
			if kind == "" || !d.Type().IsRegular() {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				out.unread(err)
				return nil
			}
			c := candidate{boxFile: boxFile{SessionFile: SessionFile{Kind: kind, Path: name, Bytes: st.Size()}, root: root, name: p},
				mtime: st.ModTime(), packed: strings.HasSuffix(p, ".zst")}
			// Codex may have one rollout live, compressed and archived: the live one is still written.
			if i, dup := seen[[2]string{kind, name}]; dup {
				if old := cs[i]; old.packed && !c.packed || old.packed == c.packed && c.Bytes > old.Bytes {
					cs[i] = c
				}
				return nil
			}
			seen[[2]string{kind, name}] = len(cs)
			cs = append(cs, c)
			return nil
		})
		_ = at.Close()
	}
	// Oldest first, so that a limit leaves out the same ones each time.
	slices.SortStableFunc(cs, func(a, b candidate) int { return a.mtime.Compare(b.mtime) })
	if r.known == nil {
		r.known = map[string]knownFile{}
	}
	kept := map[string]knownFile{}
	for _, c := range cs {
		if err := ctx.Err(); err != nil {
			out.close()
			return boxFiles{}, err
		}
		if c.Bytes == 0 {
			out.empty++
			continue
		}
		unsent := func(err error) {
			never := out.unread(err)
			if len(out.unsent) < runner.MaxBoxSessionFiles { // the server's answer has a place for each
				out.unsent = append(out.unsent, ListedFile{c.SessionFile, never})
			}
		}
		if len(out.files) >= runner.MaxBoxSessionFiles || c.Bytes > runner.MaxBoxSessionFile {
			unsent(errSessionTooLarge)
			continue
		}
		if c.packed {
			f, mtime, err := r.unpack(ctx, c.boxFile, c.mtime)
			if err != nil {
				c.Bytes = runner.MaxBoxSessionFile + 1 // unknown: no copy is known to have all of it
				unsent(err)
				continue
			}
			if f.Bytes == 0 {
				out.empty++
				continue
			}
			c.boxFile, c.mtime = f, mtime
		}
		k, ok := r.known[c.name]
		if !ok || k.size != c.Bytes || !k.mtime.Equal(c.mtime) {
			k = knownFile{size: c.Bytes, mtime: c.mtime}
			if k.sum, err = sumSession(root, c.name, c.Bytes); err != nil {
				unsent(err)
				continue
			}
		}
		c.SHA256, kept[c.name] = k.sum, k
		out.files = append(out.files, c.boxFile)
	}
	r.known = kept
	return out, nil
}

func sumSession(root *os.Root, name string, size int64) (string, error) {
	f, _, err := openSession(root, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, size)); err != nil || n != size {
		return "", errors.Join(err, fmt.Errorf("read %d of its %d bytes", n, size))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// unpack is the compressed rollout f as Codex first wrote it, so that a session has one file whether
// Codex compressed it or not, and when that was written. It is unpacked once, into a private directory
// below the home.
func (r *SessionRelay) unpack(ctx context.Context, f boxFile, changed time.Time) (_ boxFile, mtime time.Time, _ error) {
	const scratch = ".local/state/intelligence-sessions"
	dir, err := runner.OpenDir(f.root, scratch, true)
	if err != nil {
		return f, mtime, err
	}
	defer dir.Close()
	to := f.Path // a name, for this kind
	if had, err := dir.Lstat(to); err != nil || had.ModTime().Before(changed) {
		in, _, err := openSession(f.root, f.name)
		if err != nil {
			return f, mtime, err
		}
		defer in.Close()
		tmp := to + ".part"
		out, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return f, mtime, err
		}
		cmd := exec.CommandContext(ctx, "zstd", "-dcq")
		cmd.Stdin = in
		cmd.WaitDelay = time.Second
		pipe, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err == nil {
			var n int64
			if n, err = io.Copy(out, io.LimitReader(pipe, runner.MaxBoxSessionFile+1)); n > runner.MaxBoxSessionFile {
				_ = cmd.Process.Kill()
				err = errSessionTooLarge
			}
			err = errors.Join(err, cmd.Wait())
		}
		if err = errors.Join(err, out.Close()); err == nil {
			err = dir.Rename(tmp, to)
		}
		if err != nil {
			_ = dir.Remove(tmp)
			return f, mtime, err
		}
	}
	st, err := dir.Lstat(to)
	if err != nil {
		return f, mtime, err
	}
	f.name, f.Bytes = path.Join(scratch, to), st.Size()
	return f, st.ModTime(), nil
}
