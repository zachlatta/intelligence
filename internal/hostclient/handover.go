package hostclient

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Moving a run off a burst devbox (docs/architecture.md). The box saves the run's branch
// (devbox_save_branch): it commits what is uncommitted, makes a git bundle of the commits the
// default branch lacks, and sends it to the server with the host's own key. The run's home host
// starts its worktree from that bundle (create_workspace's handover). Neither pushes anything to a
// remote: a branch that no gate has checked yet must not reach GitHub.

// DevboxSaveBranchKind hands a run's branch to the server before the run leaves its devbox. Only
// devbox management queues it, for a host that reports RunHandovers.
const DevboxSaveBranchKind = "devbox_save_branch"

// MaxHandoverBytes is the largest bundle of a run's branch that the box sends and the server keeps.
const MaxHandoverBytes = 128 << 20

// SavedWorkSubject is the subject of the commit that saves a run's uncommitted work on its devbox,
// and savedWorkEmail its author.
const (
	SavedWorkSubject = "wip: save work before leaving the devbox"
	savedWorkEmail   = "intelligence@local"
)

// DevboxSaveBranchArgs name a run's workspace on its devbox and the branch checked out there.
type DevboxSaveBranchArgs struct {
	RunID       string `json:"runId"`
	WorkspaceID string `json:"workspaceId"`
	Branch      string `json:"branch"`
}

// Handover is a run's branch as its devbox handed it over: bundle ID of RunID on the server, with
// Branch at commit Head. Bytes is 0 when the default branch had every commit already, so there is
// no bundle and the worktree starts at Head.
type Handover struct {
	ID     string `json:"id"`
	RunID  string `json:"runId"`
	Branch string `json:"branch"`
	Head   string `json:"head"`
	Bytes  int64  `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// HandoverMeta is what a devbox says of the branch it hands over: SavedCommit is the first commit
// that saved uncommitted work ("" for none), Made the commits the run made on the devbox
// (runner.MadeIn): the home host's reflogs will not have them.
type HandoverMeta struct {
	Head        string
	SavedCommit string
	Made        []string
	Bytes       int64
	SHA256      string
}

// Query is m as the store request's query.
func (m HandoverMeta) Query(commandID string) url.Values {
	return url.Values{"command": {commandID}, "head": {m.Head}, "saved": {m.SavedCommit}, "made": {strings.Join(m.Made, ",")},
		"bytes": {strconv.FormatInt(m.Bytes, 10)}, "sha256": {m.SHA256}}
}

func validHandover(h Handover) error {
	switch {
	case h.ID == "" || h.RunID == "" || h.Branch == "":
		return errors.New("handover needs id, runId and branch")
	case !gitCommitSHARe.MatchString(h.Head):
		return errors.New("handover needs its head commit")
	case h.Bytes < 0 || h.Bytes > MaxHandoverBytes:
		return errors.New("handover has a bad size")
	}
	return nil
}

// HandoverLink stores and loads runs' bundles on the server, with the host's key, and devboxes' session
// files (sessionrelay.go, sessioncollect.go).
type HandoverLink struct {
	Server string
	Key    func(context.Context) (string, error)
	HTTP   *http.Client // nil follows no redirect; a call is bounded by its context
}

func (l *HandoverLink) do(ctx context.Context, method, runID string, q url.Values, body io.Reader, size int64) (*http.Response, error) {
	return l.call(ctx, method, "/api/workflow-runs/"+url.PathEscape(runID)+"/handover?"+q.Encode(), "application/octet-stream", nil, body, size)
}

// ServerRefusal is an answer of the server other than 200, in its own words.
type ServerRefusal struct {
	Status int
	Msg    string
}

func (r *ServerRefusal) Error() string { return "the Intelligence server answered: " + r.Msg }

// call asks the server for path with the host's key; the caller closes the answer's body.
func (l *HandoverLink) call(ctx context.Context, method, path, contentType string, header http.Header, body io.Reader, size int64) (*http.Response, error) {
	key, err := l.Key(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(l.Server, "/")+path, body)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = size
	}
	client := l.HTTP
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the address says nothing the reader needs
		}
		return nil, fmt.Errorf("reaching the Intelligence server: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		var out struct {
			Message string `json:"message"`
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		if json.Unmarshal(b, &out) != nil || out.Message == "" {
			out.Message = res.Status
		}
		return nil, &ServerRefusal{Status: res.StatusCode, Msg: out.Message}
	}
	return res, nil
}

// Store sends a run's bundle, body, for commandID.
func (l *HandoverLink) Store(ctx context.Context, runID, commandID string, m HandoverMeta, body io.Reader) error {
	if m.Bytes == 0 {
		body = http.NoBody
	}
	res, err := l.do(ctx, http.MethodPut, runID, m.Query(commandID), body, m.Bytes)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// Load writes h's bundle to w and checks its size and sum.
func (l *HandoverLink) Load(ctx context.Context, h Handover, w io.Writer) error {
	res, err := l.do(ctx, http.MethodGet, h.RunID, url.Values{"id": {h.ID}}, nil, 0)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return CopyHandover(w, res.Body, h.Bytes, h.SHA256)
}

// CopyHandover copies a bundle from r to w and refuses one that is not exactly size bytes with sum.
func CopyHandover(w io.Writer, r io.Reader, size int64, sum string) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, size+1))
	if err != nil {
		return fmt.Errorf("the saved work did not arrive whole: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); n != size || got != sum {
		return fmt.Errorf("the saved work arrived damaged (%d of %d bytes, or a wrong checksum)", n, size)
	}
	return nil
}

// key is the host's key: Keys' or the fixed Token.
func (l *Link) key(ctx context.Context) (string, error) {
	if l.Keys != nil {
		return l.Keys.Key(ctx)
	}
	return l.Token, nil
}

// repoGit runs git in dir with no prompt. Its error has only the end of git's own messages.
type repoGit struct {
	ctx context.Context
	dir string
}

func (g repoGit) run(args ...string) (string, error) {
	cmd := exec.CommandContext(g.ctx, "git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.WaitDelay = time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if g.ctx.Err() != nil {
			err = errors.New("ran out of time")
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = "…" + strings.ToValidUTF8(msg[len(msg)-300:], "")
		}
		return "", fmt.Errorf("git %s: %w (%s)", gitVerb(args), err, msg)
	}
	return strings.TrimSpace(string(out)), nil
}

func (g repoGit) ok(args ...string) bool { _, err := g.run(args...); return err == nil }

// gitVerb is args' git command, without its options and values.
func gitVerb(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		return args[i]
	}
	return ""
}

// handoverTemp is a new file for a bundle beside the repository's objects (never in a worktree,
// where an agent's git add would take it), and its removal.
func handoverTemp(g repoGit) (*os.File, func(), error) {
	dir, err := g.run("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, nil, err
	}
	f, err := os.CreateTemp(dir, "intelligence-handover-*")
	if err != nil {
		return nil, nil, err
	}
	return f, func() { f.Close(); os.Remove(f.Name()) }, nil
}

// saveBranch is devbox_save_branch: it saves the uncommitted work of a's worktree in a commit,
// bundles the branch and stores it on the server. The result says the branch's head and that
// commit, also when a later part failed, so whoever reads of the failure knows what the box has.
//
// The commit skips the repository's hooks. One that refuses it (the private-text check, on a file
// half done) used to lose the move, and the commit goes nowhere public: the bundle stays between
// the server and the home host, whose agent is told to make the commit again through the hooks
// before anything is pushed. Every check of a landing is as it was.
func (w *Watcher) saveBranch(ctx context.Context, cmd Command, a DevboxSaveBranchArgs) (res CommandResult, _ error) {
	res.WorkspaceID = a.WorkspaceID
	if w.Handovers == nil {
		return res, errors.New("this host cannot hand a run's branch to the server")
	}
	w.mu.Lock()
	dir := w.workspaces[a.WorkspaceID].Directory
	w.mu.Unlock()
	if dir == "" {
		return res, fmt.Errorf("no workspace %s on this host", a.WorkspaceID)
	}
	if !cmd.ExpiresAt.IsZero() { // the server asks again after this: two saves must not overlap
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, cmd.ExpiresAt)
		defer cancel()
	}
	g := repoGit{ctx, dir}
	cur, err := g.run("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return res, err
	}
	if cur != a.Branch {
		return res, fmt.Errorf("the run's worktree is on %q, not its branch %q", cur, a.Branch)
	}
	if err := commitUnsaved(g); err != nil {
		return res, err
	}
	if res.HandoverHead, err = g.run("rev-parse", "HEAD"); err != nil {
		return res, err
	}
	base := defaultBranchCommit(ctx, g)
	if res.SavedCommit, err = firstSavedCommit(g, base); err != nil {
		return res, err
	}
	f, remove, err := handoverTemp(g)
	if err != nil {
		return res, err
	}
	defer remove()
	meta := HandoverMeta{Head: res.HandoverHead, SavedCommit: res.SavedCommit}
	if base == "" || !g.ok("merge-base", "--is-ancestor", meta.Head, base) {
		ref := "refs/heads/" + a.Branch
		args := []string{"bundle", "create", "--quiet", f.Name(), ref}
		if base != "" {
			args = append(args, "^"+base)
		}
		if _, err := g.run(args...); err != nil {
			return res, err
		}
		// The agent may have committed again meanwhile: the bundle's own head is what was saved.
		if meta.Head, err = bundleHead(g, f.Name(), ref); err != nil {
			return res, err
		}
		res.HandoverHead = meta.Head
		if meta.Bytes, meta.SHA256, err = sizeAndSum(f.Name()); err != nil {
			return res, err
		}
		if limit := w.handoverLimit(); meta.Bytes > limit {
			return res, fmt.Errorf("the run's branch is %s with its uncommitted work, over the %s limit of what can be moved: large new files were added to it",
				megabytes(meta.Bytes), megabytes(limit))
		}
	}
	meta.Made, _ = runner.MadeIn(ctx, os.Environ(), dir, a.Branch, meta.Head) // the work goes home without it too
	bundle, err := os.Open(f.Name())                                          // git replaced the file handoverTemp opened
	if err != nil {
		return res, err
	}
	defer bundle.Close()
	return res, w.Handovers.Store(ctx, a.RunID, cmd.ID, meta, bundle)
}

func (w *Watcher) handoverLimit() int64 {
	if w.HandoverLimit > 0 {
		return w.HandoverLimit
	}
	return MaxHandoverBytes
}

func megabytes(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

func sizeAndSum(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}

func commitUnsaved(g repoGit) error {
	status, err := g.run("status", "--porcelain")
	if err != nil || status == "" {
		return err
	}
	if _, err := g.run("add", "-A"); err != nil {
		return err
	}
	_, err = g.run("-c", "user.name=Intelligence", "-c", "user.email="+savedWorkEmail, "-c", "commit.gpgSign=false",
		"-c", "core.hooksPath="+os.DevNull, "commit", "--quiet", "--no-verify", "-m", SavedWorkSubject)
	return err
}

// defaultBranchCommit is origin's default branch, fetched now, else as last fetched ("" if never).
func defaultBranchCommit(ctx context.Context, g repoGit) string {
	base := refreshWorkflowBase(ctx, g.dir)
	if base == "" {
		base = "origin/HEAD"
	}
	sha, err := g.run("rev-parse", "--verify", "--quiet", "refs/remotes/"+base+"^{commit}")
	if err != nil {
		return ""
	}
	return sha
}

// firstSavedCommit is the oldest commit since base that saved uncommitted work: an attempt that
// failed after its commit leaves one that the next attempt finds made.
func firstSavedCommit(g repoGit, base string) (string, error) {
	args := []string{"log", "--reverse", "--format=%H%x09%ae%x09%s", "HEAD"}
	if base != "" {
		args = append(args, "^"+base)
	}
	out, err := g.run(args...)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if sha, rest, _ := strings.Cut(line, "\t"); rest == savedWorkEmail+"\t"+SavedWorkSubject {
			return sha, nil
		}
	}
	return "", nil
}

// bundleHead is the commit that the bundle at path has for ref, its only head.
func bundleHead(g repoGit, path, ref string) (string, error) {
	out, err := g.run("bundle", "list-heads", path)
	if err != nil {
		return "", err
	}
	sha, name, _ := strings.Cut(out, " ")
	if name != ref || !gitCommitSHARe.MatchString(sha) {
		return "", errors.New("the bundle does not hold just the run's branch")
	}
	return sha, nil
}

// fetchHandover brings h's commits into the repository at cwd, for a worktree on branch, and
// returns how to forget the refs that hold them once the worktree does. The bundle is used only
// when it is whole (its sum), git verifies it, and its branch is at the head the box reported.
func (w *Watcher) fetchHandover(ctx context.Context, cwd, branch string, h Handover) (done func(), _ error) {
	g := repoGit{ctx, cwd}
	done = func() {}
	local := "refs/heads/" + branch
	if g.ok("rev-parse", "--verify", "--quiet", local) {
		if g.ok("merge-base", "--is-ancestor", h.Head, local) {
			return done, nil // this command ran before: its worktree is there
		}
		return done, fmt.Errorf("a worktree branch %s without the run's saved work already exists", branch)
	}
	refs := "refs/intelligence/handover/" + h.ID
	done = func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		forgetRefs(repoGit{ctx, cwd}, refs)
	}
	// The default branch first: the bundle leaves out what it has.
	refreshWorkflowBase(ctx, cwd)
	if h.Bytes == 0 {
		return done, needCommit(g, h.Head, refs+"/head")
	}
	if w.Handovers == nil {
		return done, errors.New("this host cannot fetch a run's saved work from the server")
	}
	f, remove, err := handoverTemp(g)
	if err != nil {
		return done, err
	}
	defer remove()
	if err := w.Handovers.Load(ctx, h, f); err != nil {
		return done, err
	}
	if err := f.Close(); err != nil {
		return done, err
	}
	needs, err := bundlePrerequisites(f.Name())
	if err != nil {
		return done, err
	}
	for i, sha := range needs {
		if err := needCommit(g, sha, refs+"/base-"+strconv.Itoa(i)); err != nil {
			return done, err
		}
	}
	if _, err := g.run("bundle", "verify", "--quiet", f.Name()); err != nil {
		return done, err
	}
	ref := "refs/heads/" + h.Branch
	head, err := bundleHead(g, f.Name(), ref)
	if err != nil {
		return done, err
	}
	if head != h.Head {
		return done, fmt.Errorf("the saved work is at commit %.12s, not at %.12s as the devbox reported", head, h.Head)
	}
	_, err = g.run("fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", f.Name(), "+"+ref+":"+refs+"/head")
	return done, err
}

func forgetRefs(g repoGit, prefix string) {
	out, _ := g.run("for-each-ref", "--format=%(refname)", prefix)
	for ref := range strings.FieldsSeq(out) {
		_, _ = g.run("update-ref", "-d", ref)
	}
}

// needCommit makes sure the repository has commit sha, held by ref: one the default branch no
// longer has (it was force-pushed since the box bundled) is fetched by its id.
func needCommit(g repoGit, sha, ref string) error {
	if !g.ok("cat-file", "-e", sha+"^{commit}") {
		if _, err := g.run("fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "origin", "+"+sha+":"+ref); err != nil {
			return fmt.Errorf("the saved work builds on commit %.12s, which neither this clone nor origin has: %w", sha, err)
		}
		return nil
	}
	_, err := g.run("update-ref", ref, sha)
	return err
}

// bundlePrerequisites are the commits that the bundle at path builds on and does not hold.
func bundlePrerequisites(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	first, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, "# v") || !strings.HasSuffix(first, " git bundle\n") {
		return nil, errors.New("the saved work is not a git bundle")
	}
	var needs []string
	for {
		line, err := r.ReadString('\n')
		if err != nil || len(needs) > 10_000 {
			return nil, errors.New("the saved work's bundle header is damaged")
		}
		if line == "\n" {
			return needs, nil
		}
		if rest, ok := strings.CutPrefix(line, "-"); ok {
			sha, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
			if !gitCommitSHARe.MatchString(sha) {
				return nil, errors.New("the saved work's bundle header is damaged")
			}
			needs = append(needs, sha)
		}
	}
}

// checkHandedOver says whether the worktree at dir has h's work: Paseo checks out an existing
// branch of the same name instead of the base it is asked for.
func checkHandedOver(ctx context.Context, dir string, h Handover) error {
	if !(repoGit{ctx, filepath.Clean(dir)}).ok("merge-base", "--is-ancestor", h.Head, "HEAD") {
		return fmt.Errorf("its worktree does not have the run's saved work (commit %.12s)", h.Head)
	}
	return nil
}
