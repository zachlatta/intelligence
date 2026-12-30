// Package gitproxy takes the pushes of V2 runs (docs/workflows.md, Merging pushed branches). It is the write half of
// the gateway's /git/ route for a run: reads go on to GitHub, and a push ends here and never reaches it.
//
// A run pushes one branch, merge/<target branch>/<run>. Anything else is refused with a sentence that has the right
// command in it. The answer is decided before Git reads a commit, and it is Git's own way to refuse (report-status), so
// the agent reads it whatever state its checkout is in: this server never says "fetch first", which starts a rebase.
//
// What is kept on this machine is a cache: the target's history, under refs/mirror/<branch>, which no client can push
// to. Commits that were taken are kept by Rules, in the database, before the push is answered.
package gitproxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MaxPush is the largest push, and MaxBundle the largest change that is kept.
	MaxPush   = 100 << 20
	MaxBundle = 50 << 20

	fetchLimit = 10 * time.Minute // a large repository's first fetch takes minutes
	zeroes     = "0000000000000000000000000000000000000000"
)

// Push is what a run asks to push.
type Push struct {
	Account   int64
	Run       string
	Repo      string // github.com/<owner>/<name>, lower case
	Ref, SHA  string
	Deletes   bool
	RefsCount int // how many refs the push names
}

// Commits is a push whose commits were read.
type Commits struct {
	TargetHead string   // the target's newest commit then, which the commits are read against
	Files      []string // the paths they change
	Bundle     []byte   // the commits that the target lacks, as a Git bundle
}

// Rules decide on a push. A Refused error is the sentence that Git shows; any other means that nobody could decide.
type Rules interface {
	// Target is the branch that the run's work merges into.
	Target(ctx context.Context, account int64, run, repo string) (string, error)
	// Check says whether p may be pushed, before its commits are read.
	Check(ctx context.Context, p Push) error
	// Accept keeps p with its commits. Once it returns nil they are safe.
	Accept(ctx context.Context, p Push, c Commits) error
}

// Refused is a refusal in words for whoever pushed.
type Refused string

func (r Refused) Error() string { return string(r) }

// Remote is where the target is read, and the login for it: an Authorization header.
type Remote struct{ URL, Authorization string }

// Server answers the pushes. Dir is its cache.
type Server struct {
	Dir   string
	Rules Rules
	Logf  func(format string, args ...any)

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (s *Server) lock(key string) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	l := s.locks[key]
	if l == nil {
		l = new(sync.Mutex)
		s.locks[key] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// env is git's: no configuration, prompt or helper of this machine's.
func env(home string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:http:file", "LC_ALL=C"}
}

func (s *Server) git(ctx context.Context, dir string, extra []string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	var out, msg bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = dir, append(env(s.Dir), extra...), stdin, &out, &msg, 2*time.Second
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("git %s: %w: %s", strings.Join(args[:min(1, len(args))], ""), err, clip(strings.TrimSpace(msg.String()), 500))
	}
	return out.Bytes(), nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// mirror is the cache of one account's repository, with branch's history up to now. Its name says nothing.
func (s *Server) mirror(ctx context.Context, account int64, repo, branch string, from Remote) (dir, head string, err error) {
	sum := sha256.Sum256([]byte(strconv.FormatInt(account, 10) + " " + repo))
	dir = filepath.Join(s.Dir, hex.EncodeToString(sum[:12])+".git")
	defer s.lock(dir)()
	ctx, cancel := context.WithTimeout(ctx, fetchLimit)
	defer cancel()
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", err
		}
		if _, err := s.git(ctx, dir, nil, nil, "init", "--quiet", "--bare", "--template="); err != nil {
			return "", "", err
		}
	}
	var login []string
	if from.Authorization != "" {
		login = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: " + from.Authorization}
	}
	ref := "refs/mirror/" + branch
	if _, err := s.git(ctx, dir, login, nil, "-c", "http.followRedirects=false", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--", from.URL, "+refs/heads/"+branch+":"+ref); err != nil {
		return "", "", err
	}
	out, err := s.git(ctx, dir, nil, nil, "rev-parse", "--verify", ref+"^{commit}")
	return dir, strings.TrimSpace(string(out)), err
}

// Refs answers GET info/refs?service=git-receive-pack for run: the target's history under its other name, so that the
// client sends only what is new, and no branch that a push could be compared with.
func (s *Server) Refs(w http.ResponseWriter, r *http.Request, account int64, run, repo string, from Remote) {
	target, err := s.Rules.Target(r.Context(), account, run, repo)
	if err != nil {
		s.fail(w, err)
		return
	}
	dir, _, err := s.mirror(r.Context(), account, repo, target, from)
	if err != nil {
		s.fail(w, err)
		return
	}
	out, err := s.git(r.Context(), dir, nil, nil, "receive-pack", "--stateless-rpc", "--http-backend-info-refs", dir)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(append(pkt("# service=git-receive-pack\n"), "0000"...))
	_, _ = w.Write(out)
}

// fail answers a request that no push came with yet.
func (s *Server) fail(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	var no Refused
	if errors.As(err, &no) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, string(no)+"\n")
		return
	}
	s.logf("git proxy: %v", err)
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, "Intelligence cannot take a push right now, and took nothing. Push again in a minute.\n")
}

type command struct{ old, sha, ref string }

var oidRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// readCommands reads the commands before a push's pack, and returns them as they came, too.
func readCommands(r *bufio.Reader) (cmds []command, caps string, raw []byte, err error) {
	for len(raw) < 1<<20 {
		head := make([]byte, 4)
		if _, err := io.ReadFull(r, head); err != nil {
			return nil, "", nil, err
		}
		raw = append(raw, head...)
		n, err := strconv.ParseUint(string(head), 16, 16)
		if err != nil || n > 0 && n < 5 {
			return nil, "", nil, errors.New("not a Git push")
		}
		if n == 0 {
			return cmds, caps, raw, nil
		}
		body := make([]byte, n-4)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, "", nil, err
		}
		raw = append(raw, body...)
		line, c, first := strings.Cut(string(body), "\x00")
		if first {
			caps = c
		}
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 3)
		if len(f) != 3 || !oidRE.MatchString(f[0]) || !oidRE.MatchString(f[1]) {
			return nil, "", nil, errors.New("this server takes a plain push only (not a signed or shallow one)")
		}
		cmds = append(cmds, command{f[0], f[1], f[2]})
	}
	return nil, "", nil, errors.New("too many refs in one push")
}

func pkt(s string) []byte { return fmt.Appendf(nil, "%04x%s", len(s)+4, s) }

// refuse answers a push as Git refuses one: why for each ref, and in full as the remote's words.
func refuse(w http.ResponseWriter, cmds []command, caps, why string) {
	var report bytes.Buffer
	report.Write(pkt("unpack ok\n"))
	short, _, _ := strings.Cut(why, "\n")
	for _, c := range cmds {
		report.Write(pkt("ng " + c.ref + " " + clip(short, 900) + "\n"))
	}
	report.WriteString("0000")
	out := report.Bytes()
	if strings.Contains(" "+strings.TrimSpace(caps)+" ", " side-band-64k ") {
		var b bytes.Buffer
		for line := range strings.SplitSeq(strings.TrimSpace(why), "\n") {
			b.Write(pkt("\x02" + clip(line, 900) + "\n"))
		}
		b.Write(pkt("\x01" + string(out)))
		b.WriteString("0000")
		out = b.Bytes()
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out)
}

const tryAgain = "Intelligence could not take this push just now, and took nothing. Push again in a minute."

// Receive answers POST git-receive-pack for run.
func (s *Server) Receive(w http.ResponseWriter, r *http.Request, account int64, run, repo string, from Remote) {
	ctx := r.Context()
	var src io.Reader = http.MaxBytesReader(w, r.Body, MaxPush)
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(src)
		if err != nil {
			http.Error(w, "not a Git push", http.StatusBadRequest)
			return
		}
		src = io.LimitReader(z, MaxPush)
	}
	body := bufio.NewReader(src)
	cmds, caps, raw, err := readCommands(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(cmds) == 0 { // Git asks first whether it may push at all
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		return
	}
	no := func(err error) {
		_, _ = io.Copy(io.Discard, body) // Git reads the answer once it has sent all
		var why Refused
		if !errors.As(err, &why) {
			s.logf("git proxy: push of run %s to %s: %v", run, repo, err)
			why = tryAgain
		}
		refuse(w, cmds, caps, string(why))
	}
	p := Push{Account: account, Run: run, Repo: repo, Ref: cmds[0].ref, SHA: cmds[0].sha, RefsCount: len(cmds)}
	for _, c := range cmds {
		p.Deletes = p.Deletes || c.sha == zeroes
	}
	if err := s.Rules.Check(ctx, p); err != nil {
		no(err)
		return
	}
	answer, commits, err := s.read(ctx, p, io.MultiReader(bytes.NewReader(raw), body), from)
	if err != nil {
		no(err)
		return
	}
	if err := s.Rules.Accept(ctx, p, commits); err != nil {
		no(err)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(answer)
}

// read has git take p in a repository of its own, which goes again, and reads its commits against the target.
func (s *Server) read(ctx context.Context, p Push, pushed io.Reader, from Remote) (answer []byte, c Commits, err error) {
	target, err := s.Rules.Target(ctx, p.Account, p.Run, p.Repo)
	if err != nil {
		return nil, c, err
	}
	mirror, head, err := s.mirror(ctx, p.Account, p.Repo, target, from)
	if err != nil {
		return nil, c, err
	}
	tmp, err := os.MkdirTemp(s.Dir, "push-")
	if err != nil {
		return nil, c, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if _, err := s.git(ctx, tmp, nil, nil, "init", "--quiet", "--bare", "--template="); err != nil {
		return nil, c, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "objects", "info", "alternates"), []byte(filepath.Join(mirror, "objects")+"\n"), 0o600); err != nil {
		return nil, c, err
	}
	if answer, err = s.git(ctx, tmp, nil, pushed, "receive-pack", "--stateless-rpc", tmp); err != nil {
		return nil, c, err
	}
	at, err := s.git(ctx, tmp, nil, nil, "rev-parse", "--verify", "--quiet", p.Ref+"^{commit}")
	if err != nil || strings.TrimSpace(string(at)) != p.SHA {
		return nil, c, Refused("Git could not read all the commits of this push, so nothing was taken. Run git fetch origin, then push again.")
	}
	c.TargetHead = head
	ahead, err := s.git(ctx, tmp, nil, nil, "rev-list", "--count", p.SHA, "^"+head)
	if err != nil {
		return nil, c, err
	}
	if strings.TrimSpace(string(ahead)) == "0" {
		return nil, c, Refused(target + " already has this commit: there is nothing to merge. Go on with the step without a push.")
	}
	base, err := s.git(ctx, tmp, nil, nil, "merge-base", head, p.SHA)
	if err != nil {
		return nil, c, Refused("This branch shares no history with " + target + ", so it cannot be merged.")
	}
	files, err := s.git(ctx, tmp, nil, nil, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", "--no-renames", strings.TrimSpace(string(base)), p.SHA)
	if err != nil {
		return nil, c, err
	}
	c.Files = strings.FieldsFunc(string(files), func(r rune) bool { return r == 0 })
	if c.Bundle, err = s.git(ctx, tmp, nil, nil, "bundle", "create", "--quiet", "-", p.Ref, "^"+head); err != nil {
		return nil, c, err
	}
	if len(c.Bundle) > MaxBundle {
		return nil, c, Refused(fmt.Sprintf("This change is over the limit of %d MiB. Take large files out of its commits.", MaxBundle>>20))
	}
	return answer, c, nil
}
