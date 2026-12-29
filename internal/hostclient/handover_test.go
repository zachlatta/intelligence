package hostclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// moveRepos are a run's devbox and its home host, each with its own clone of an origin that refuses
// every push once made, and a server that keeps the last bundle stored.
type moveRepos struct {
	t                      *testing.T
	origin, box, tree      string // tree is the run's worktree on the box, on branch wf-work
	home, pushes           string
	mu                     sync.Mutex
	bundle                 []byte
	meta                   HandoverMeta
	onHome, onBox          *Watcher
	damage                 func([]byte) []byte
	storeStatus, loadCount int
}

func newMoveRepos(t *testing.T) *moveRepos {
	t.Helper()
	root := t.TempDir()
	m := &moveRepos{t: t, origin: filepath.Join(root, "origin.git"), box: filepath.Join(root, "box"), tree: filepath.Join(root, "tree"),
		home: filepath.Join(root, "home"), pushes: filepath.Join(root, "pushes")}
	worktreeGit(t, root, "init", "--quiet", "--bare", "--initial-branch=main", m.origin)
	worktreeGit(t, root, "clone", "--quiet", m.origin, m.box)
	worktreeGit(t, m.box, "switch", "--quiet", "-C", "main")
	m.commit(m.box, "README.md", "start\n")
	worktreeGit(t, m.box, "push", "--quiet", "origin", "main")
	worktreeGit(t, root, "clone", "--quiet", m.origin, m.home)
	m.script(filepath.Join(m.origin, "hooks", "pre-receive"), "cat >> '"+m.pushes+"'; exit 1")
	worktreeGit(t, m.box, "worktree", "add", "--quiet", "-b", "wf-work", m.tree, "origin/main")

	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	link := &HandoverLink{Server: srv.URL, Key: func(context.Context) (string, error) { return "key", nil }}
	m.onBox = &Watcher{Handovers: link, workspaces: map[string]paseo.Workspace{"ws": {ID: "ws", Directory: m.tree}}}
	m.onHome = &Watcher{Handovers: link}
	return m
}

func (m *moveRepos) script(path, body string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

func (m *moveRepos) write(dir, file, text string) {
	m.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *moveRepos) commit(dir, file, text string) string {
	m.t.Helper()
	m.write(dir, file, text)
	worktreeGit(m.t, dir, "add", "-A")
	worktreeGit(m.t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false", "commit", "--quiet", "-m", file)
	return worktreeGit(m.t, dir, "rev-parse", "HEAD")
}

// setMain moves origin's default branch to commit, which dir has, without a push.
func (m *moveRepos) setMain(dir, commit string) {
	m.t.Helper()
	worktreeGit(m.t, m.origin, "fetch", "--quiet", dir, "+"+commit+":refs/heads/main")
}

func (m *moveRepos) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer key" || r.URL.Path != "/api/workflow-runs/run-1/handover" {
		http.Error(w, "{}", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		m.loadCount++
		b := m.bundle
		if m.damage != nil {
			b = m.damage(bytes.Clone(b))
		}
		_, _ = w.Write(b)
		return
	}
	if m.storeStatus != 0 {
		w.WriteHeader(m.storeStatus)
		_, _ = io.WriteString(w, `{"message": "not now"}`)
		return
	}
	q := r.URL.Query()
	m.bundle, _ = io.ReadAll(r.Body)
	m.meta = HandoverMeta{Head: q.Get("head"), SavedCommit: q.Get("saved"), Made: strings.FieldsFunc(q.Get("made"), func(c rune) bool { return c == ',' }), SHA256: q.Get("sha256")}
	m.meta.Bytes, _ = strconv.ParseInt(q.Get("bytes"), 10, 64)
	if q.Get("command") != "c1" || int64(len(m.bundle)) != m.meta.Bytes || r.ContentLength != m.meta.Bytes {
		http.Error(w, "{}", http.StatusBadRequest)
	}
}

func (m *moveRepos) save() (CommandResult, error) {
	m.t.Helper()
	args, _ := json.Marshal(DevboxSaveBranchArgs{RunID: "run-1", WorkspaceID: "ws", Branch: "wf-work"})
	return m.onBox.Execute(m.t.Context(), Command{ID: "c1", Kind: DevboxSaveBranchKind, Args: args})
}

func (m *moveRepos) mustSave() CommandResult {
	m.t.Helper()
	res, err := m.save()
	if err != nil {
		m.t.Fatal(err)
	}
	if res.HandoverHead != m.meta.Head || res.SavedCommit != m.meta.SavedCommit || res.HandoverHead != worktreeGit(m.t, m.tree, "rev-parse", "HEAD") {
		m.t.Errorf("result = %+v, stored %+v", res, m.meta)
	}
	return res
}

func (m *moveRepos) handover() Handover {
	return Handover{ID: "h-1", RunID: "run-1", Branch: "wf-work", Head: m.meta.Head, Bytes: m.meta.Bytes, SHA256: m.meta.SHA256}
}

// fetch brings h to the home clone and starts a worktree from it as create_workspace does.
func (m *moveRepos) fetch(h Handover) (tree string, _ error) {
	m.t.Helper()
	forget, err := m.onHome.fetchHandover(m.t.Context(), m.home, "wf-work", h)
	defer func() {
		forget()
		if refs := worktreeGit(m.t, m.home, "for-each-ref", "refs/intelligence"); refs != "" {
			m.t.Errorf("refs left at home:\n%s", refs)
		}
		if left, _ := filepath.Glob(filepath.Join(m.home, ".git", "intelligence-handover-*")); len(left) > 0 {
			m.t.Errorf("files left at home: %v", left)
		}
	}()
	if err != nil {
		return "", err
	}
	tree = m.home + "-tree"
	worktreeGit(m.t, m.home, "worktree", "add", "--quiet", "-b", "wf-work", tree, h.Head)
	return tree, checkHandedOver(m.t.Context(), tree, h)
}

func (m *moveRepos) noPushes() {
	m.t.Helper()
	if b, err := os.ReadFile(m.pushes); err == nil {
		m.t.Errorf("origin saw pushes:\n%s", b)
	}
	if refs := worktreeGit(m.t, m.origin, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		m.t.Errorf("origin's refs = %q", refs)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(b)
}

// The bundle has the branch's commits and its uncommitted work, only what the default branch
// lacks, and a commit hook that refuses the work does not stop it.
func TestSaveBranchKeepsWorkThatAHookRefuses(t *testing.T) {
	t.Parallel()
	m := newMoveRepos(t)
	base := worktreeGit(t, m.tree, "rev-parse", "HEAD")
	m.commit(m.tree, "done.txt", "committed\n")
	hooks := filepath.Join(filepath.Dir(m.box), "hooks")
	m.script(filepath.Join(hooks, "pre-commit"), "exit 1")
	m.script(filepath.Join(hooks, "commit-msg"), "exit 1")
	worktreeGit(t, m.box, "config", "core.hooksPath", hooks)
	m.write(m.tree, "half.txt", "half done\n")
	res := m.mustSave()
	if done := worktreeGit(t, m.tree, "rev-parse", "HEAD^"); !slices.Equal(m.meta.Made, []string{res.HandoverHead, done}) {
		t.Errorf("made there: %v, want %s and %s", m.meta.Made, res.HandoverHead, done)
	}
	if res.SavedCommit != res.HandoverHead {
		t.Errorf("saved commit = %q, want the head %s", res.SavedCommit, res.HandoverHead)
	}
	path := filepath.Join(t.TempDir(), "bundle")
	m.write(filepath.Dir(path), "bundle", string(m.bundle))
	if needs, err := bundlePrerequisites(path); err != nil || len(needs) != 1 || needs[0] != base {
		t.Errorf("the bundle builds on %v (%v), want just %s", needs, err, base)
	}
	// Asked again, after the agent committed more: the first unchecked commit is still named.
	m.script(filepath.Join(hooks, "pre-commit"), "exit 0")
	m.script(filepath.Join(hooks, "commit-msg"), "exit 0")
	m.commit(m.tree, "more.txt", "more\n")
	if again := m.mustSave(); again.SavedCommit != res.SavedCommit || again.HandoverHead == res.HandoverHead {
		t.Errorf("second save = %+v, want the same saved commit %s and a new head", again, res.SavedCommit)
	}
	tree, err := m.fetch(m.handover())
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(tree, "done.txt")) + readFile(t, filepath.Join(tree, "half.txt")) + readFile(t, filepath.Join(tree, "more.txt")); got != "committed\nhalf done\nmore\n" {
		t.Errorf("home has %q", got)
	}
	m.noPushes()
}

func TestSaveBranchRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		setup func(*moveRepos)
		want  []string
	}{
		"unknown workspace": {func(m *moveRepos) { m.onBox.workspaces = nil }, []string{"no workspace ws"}},
		"another branch": {func(m *moveRepos) { worktreeGit(m.t, m.tree, "switch", "--quiet", "-c", "other") },
			[]string{`"other"`, `"wf-work"`}},
		"too large":      {func(m *moveRepos) { m.onBox.HandoverLimit = 100 }, []string{"limit", "MiB"}},
		"server says no": {func(m *moveRepos) { m.storeStatus = http.StatusConflict }, []string{"not now"}},
		"no server":      {func(m *moveRepos) { m.onBox.Handovers = nil }, []string{"cannot hand"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMoveRepos(t)
			m.write(m.tree, "secret.txt", "sentinel text\n")
			c.setup(m)
			res, err := m.save()
			if err == nil {
				t.Fatal("it was saved")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error = %v, want it to say %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "sentinel") {
				t.Errorf("the error has the work's content: %v", err)
			}
			if name == "too large" && res.HandoverHead == "" {
				t.Error("the result does not name the commit the box has")
			}
			if m.bundle != nil {
				t.Error("a bundle was stored")
			}
			m.noPushes()
		})
	}
}

// A branch with nothing the default branch lacks needs no bundle: home starts at its commit.
func TestSaveBranchWithNothingNew(t *testing.T) {
	t.Parallel()
	m := newMoveRepos(t)
	if res := m.mustSave(); m.meta.Bytes != 0 || res.SavedCommit != "" || len(m.meta.Made) != 0 {
		t.Errorf("stored %+v", m.meta)
	}
	m.setMain(m.box, m.commit(m.box, "later.txt", "later\n"))
	if _, err := m.fetch(m.handover()); err != nil {
		t.Fatal(err)
	}
	if m.loadCount != 0 {
		t.Error("home asked for a bundle there is not")
	}
}

// Home fetches what the bundle builds on, also when the default branch moved or was force-pushed.
func TestFetchHandoverAfterTheDefaultBranchChanged(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*moveRepos){
		"moved before the save": func(m *moveRepos) {
			m.setMain(m.box, m.commit(m.box, "landed.txt", "landed\n"))
			worktreeGit(m.t, m.tree, "fetch", "--quiet", "origin")
			worktreeGit(m.t, m.tree, "reset", "--quiet", "--hard", "origin/main")
			m.commit(m.tree, "done.txt", "committed\n")
			m.mustSave()
		},
		"force-pushed before the save": func(m *moveRepos) {
			m.commit(m.tree, "done.txt", "committed\n")
			worktreeGit(m.t, m.box, "switch", "--quiet", "--orphan", "rewritten")
			m.setMain(m.box, m.commit(m.box, "new.txt", "rewritten\n"))
			m.mustSave()
		},
		"force-pushed after the save": func(m *moveRepos) {
			landed := m.commit(m.box, "landed.txt", "landed\n")
			m.setMain(m.box, landed)
			worktreeGit(m.t, m.tree, "reset", "--quiet", "--hard", landed)
			m.commit(m.tree, "done.txt", "committed\n")
			m.mustSave()
			worktreeGit(m.t, m.box, "switch", "--quiet", "--orphan", "rewritten")
			m.setMain(m.box, m.commit(m.box, "new.txt", "rewritten\n"))
		},
		"away from the box": func(m *moveRepos) {
			m.commit(m.tree, "done.txt", "committed\n")
			worktreeGit(m.t, m.box, "remote", "set-url", "origin", filepath.Join(m.t.TempDir(), "gone"))
			m.mustSave()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMoveRepos(t)
			change(m)
			tree, err := m.fetch(m.handover())
			if err != nil {
				t.Fatal(err)
			}
			if got := worktreeGit(t, tree, "rev-parse", "HEAD"); got != m.meta.Head {
				t.Errorf("home is at %s, want %s", got, m.meta.Head)
			}
			m.noPushes()
		})
	}
}

// Home uses nothing it cannot check: each of these is an error, and no worktree.
func TestFetchHandoverRefusals(t *testing.T) {
	t.Parallel()
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	for name, c := range map[string]struct {
		change func(*moveRepos, *Handover)
		want   string
	}{
		"damaged":   {func(m *moveRepos, _ *Handover) { m.damage = func(b []byte) []byte { b[len(b)-9] ^= 1; return b } }, "arrived damaged"},
		"cut short": {func(m *moveRepos, _ *Handover) { m.damage = func(b []byte) []byte { return b[:len(b)/2] } }, "arrived damaged"},
		"too long":  {func(m *moveRepos, _ *Handover) { m.damage = func(b []byte) []byte { return append(b, 'x') } }, "arrived damaged"},
		"not a bundle": {func(m *moveRepos, h *Handover) {
			m.bundle = []byte("plain text\n")
			h.Bytes, h.SHA256 = int64(len(m.bundle)), sum(m.bundle)
		}, "not a git bundle"},
		"a bad pack with a good sum": {func(m *moveRepos, h *Handover) {
			m.bundle[len(m.bundle)-9] ^= 1
			h.SHA256 = sum(m.bundle)
		}, "git"},
		"another head":   {func(m *moveRepos, h *Handover) { h.Head = worktreeGit(m.t, m.tree, "rev-parse", "HEAD~1") }, "not at"},
		"another branch": {func(_ *moveRepos, h *Handover) { h.Branch = "other" }, "does not hold just the run's branch"},
		"a base nobody has": {func(m *moveRepos, _ *Handover) {
			worktreeGit(m.t, m.home, "remote", "set-url", "origin", filepath.Join(m.t.TempDir(), "gone"))
		}, "neither this clone nor origin has"},
		"a branch of that name": {func(m *moveRepos, _ *Handover) { worktreeGit(m.t, m.home, "branch", "wf-work") }, "already exists"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMoveRepos(t)
			landed := m.commit(m.box, "landed.txt", "landed\n") // the home clone has yet to fetch it
			m.setMain(m.box, landed)
			worktreeGit(t, m.tree, "reset", "--quiet", "--hard", landed)
			m.commit(m.tree, "done.txt", "committed\n")
			m.mustSave()
			h := m.handover()
			c.change(m, &h)
			_, err := m.fetch(h)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
			if name == "a branch of that name" && !strings.Contains(err.Error(), "worktree") {
				t.Errorf("error = %v: the server gives the retry a fresh branch only for a worktree's", err)
			}
		})
	}
}

// A worktree that Paseo made from an old branch of the same name is not taken for the run's work.
func TestCheckHandedOver(t *testing.T) {
	t.Parallel()
	m := newMoveRepos(t)
	head := m.commit(m.tree, "done.txt", "committed\n")
	if err := checkHandedOver(t.Context(), m.tree, Handover{Head: head}); err != nil {
		t.Error(err)
	}
	if err := checkHandedOver(t.Context(), m.box, Handover{Head: head}); err == nil {
		t.Error("a worktree without the work passed")
	}
}

func TestHandoverCommandsAreChecked(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("1", 40)
	good := `{"cwd":"/w","worktree":true,"branch":"b","handover":{"id":"h","runId":"r","branch":"b","head":"` + head + `"}}`
	if _, err := ParseCommand(CreateWorkspaceKind, json.RawMessage(good)); err != nil {
		t.Errorf("%s: %v", good, err)
	}
	for kind, all := range map[string][]string{
		CreateWorkspaceKind: {
			strings.Replace(good, `"worktree":true,`, "", 1), strings.Replace(good, `"branch":"b","handover"`, `"handover"`, 1),
			strings.Replace(good, `"worktree"`, `"base":"origin/b","worktree"`, 1), strings.Replace(good, head, "HEAD", 1), strings.Replace(good, `"id":"h",`, "", 1)},
		DevboxSaveBranchKind: {`{}`, `{"runId":"r","workspaceId":"w"}`, `{"runId":"r","branch":"b"}`, `{"runId":"r","workspaceId":"w","branch":"HEAD"}`,
			`{"runId":"r","workspaceId":"w","branch":"b","directory":"/w"}`},
		"devbox_push_branch": {`{"runId":"r","workspaceId":"w","branch":"b"}`},
	} {
		for _, args := range all {
			if _, err := ParseCommand(kind, json.RawMessage(args)); err == nil {
				t.Errorf("%s %s was accepted", kind, args)
			}
		}
	}
}
