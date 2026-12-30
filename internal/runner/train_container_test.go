package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	testTrainID  = "0123abcd-0000-4000-8000-000000007001"
	testTrainCmd = "0123abcd-0000-4000-8000-000000007002"
	testTrainImg = "ghcr.io/acme/intelligence-runtime@sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

func testTrainRunID(n int) string {
	return fmt.Sprintf("0123abcd-0000-4000-8000-000000008%03d", n)
}

type trainTestRepo struct {
	t      *testing.T
	dir    string
	remote string
	work   string
	rules  ReleaseRules
	base   string
}

func newTrainTestRepo(t *testing.T, rules ReleaseRules, queueFile, gatesFile string, extra map[string]string) *trainTestRepo {
	t.Helper()
	dir := t.TempDir()
	remote := filepath.Join(dir, "remote.git")
	work := filepath.Join(dir, "seed")
	env := queueIdentity(os.Environ())
	gitT(t, dir, "init", "-q", "--bare", "--initial-branch=main", remote)
	gitT(t, remote, "config", "receive.denyNonFastForwards", "true")
	gitT(t, remote, "config", "receive.denyDeletes", "true")
	gitT(t, dir, "clone", "-q", remote, work)
	gitT(t, work, "config", "user.name", "Test")
	gitT(t, work, "config", "user.email", "test@example.com")

	files := map[string]string{
		"README.md": "hello\n",
	}
	if queueFile != "" {
		files[QueueFile] = queueFile
	}
	if gatesFile != "" {
		files[GatesFile] = gatesFile
	}
	rulesBytes, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	files[ReleaseFile] = string(rulesBytes) + "\n"
	for k, v := range extra {
		files[k] = v
	}
	for rel, content := range files {
		full := filepath.Join(work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, work, "add", "--all")
	if _, err := git(t.Context(), env, work, "commit", "-q", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	gitT(t, work, "push", "-q", "origin", "HEAD:refs/heads/main")
	base, err := git(t.Context(), env, work, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return &trainTestRepo{t: t, dir: dir, remote: remote, work: work, rules: rules, base: base}
}

func (r *trainTestRepo) remoteURL() string { return "file://" + r.remote }

func (r *trainTestRepo) remoteMain() string {
	r.t.Helper()
	out, err := git(r.t.Context(), queueIdentity(os.Environ()), r.remote, "rev-parse", "refs/heads/main")
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *trainTestRepo) advanceMain(msg string, files map[string]string) string {
	r.t.Helper()
	env := queueIdentity(os.Environ())
	gitT(r.t, r.work, "checkout", "-q", "main")
	gitT(r.t, r.work, "pull", "-q", "--ff-only", "origin", "main")
	for rel, content := range files {
		full := filepath.Join(r.work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	gitT(r.t, r.work, "add", "--all")
	if _, err := git(r.t.Context(), env, r.work, "commit", "-q", "-m", msg); err != nil {
		r.t.Fatal(err)
	}
	gitT(r.t, r.work, "push", "-q", "origin", "HEAD:refs/heads/main")
	sha, err := git(r.t.Context(), env, r.work, "rev-parse", "HEAD")
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *trainTestRepo) makeItem(idx int, reqID int64, msg string, files map[string]string, bundlesDir string) (ContainerTrainItem, []byte) {
	r.t.Helper()
	env := queueIdentity(os.Environ())
	branch := fmt.Sprintf("item-%d", idx)
	gitT(r.t, r.work, "checkout", "-q", "-B", branch, r.base)
	for rel, content := range files {
		full := filepath.Join(r.work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	gitT(r.t, r.work, "add", "--all")
	if _, err := git(r.t.Context(), env, r.work, "commit", "-q", "-m", msg); err != nil {
		r.t.Fatal(err)
	}
	head, err := git(r.t.Context(), env, r.work, "rev-parse", "HEAD")
	if err != nil {
		r.t.Fatal(err)
	}
	raw, err := ChangeBundle(r.t.Context(), env, r.work, r.base, head, MaxChangeBundle)
	if err != nil {
		r.t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])
	bundleID := fmt.Sprintf("bundle-%d", idx)
	if bundlesDir != "" {
		if err := os.MkdirAll(bundlesDir, 0o700); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundlesDir, trainBundleFile(bundleID)), raw, 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	gitT(r.t, r.work, "checkout", "-q", "main")
	return ContainerTrainItem{
		RequestID:   reqID,
		RunID:       testTrainRunID(idx),
		BundleID:    bundleID,
		BundleSHA:   sumHex,
		BundleBytes: int64(len(raw)),
		BaseSHA:     r.base,
		HeadSHA:     head,
		Title:       msg,
	}, raw
}

func defaultContainerTrainRules() ReleaseRules {
	return ReleaseRules{
		Branch:         "main",
		Lane:           "production",
		Watch:          "1m",
		Schema:         []string{"internal/db/migrations/"},
		Ancestors:      []string{},
		MigrationOrder: "timestamp",
		Migrations:     []string{"internal/db/migrations/"},
		Preflight:      "test -f README.md",
		Suite:          "test -n \"$INTELLIGENCE_LAND_RANGE\"",
		Docker:         "true",
		Compatibility:  "test -d internal/db/migrations",
		CI:             []string{"secrets"},
		Conditional:    map[string]string{},
		Health:         "intelligence:healthz",
		BotStart:       "any",
		Post:           []string{"intelligence:version"},
	}
}

func TestTrainPrepareHappyPathBatch3(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	gates := "checks:\n  - name: public-check\n    run: test -f a.txt && test -n \"$INTELLIGENCE_LAND_RANGE\"\n    public: true\n"
	repo := newTrainTestRepo(t, rules, "mode land\n", gates, nil)

	bundlesDir := filepath.Join(t.TempDir(), "bundles")
	workDir := filepath.Join(t.TempDir(), "train")
	item1, _ := repo.makeItem(1, 101, "add a", map[string]string{"a.txt": "one\n"}, bundlesDir)
	item2, _ := repo.makeItem(2, 102, "add b", map[string]string{"b.txt": "two\n"}, bundlesDir)
	item3, _ := repo.makeItem(3, 103, "add c", map[string]string{"c.txt": "three\n"}, bundlesDir)

	out, err := TrainPrepare(t.Context(), TrainPrepareInput{
		TrainID:     testTrainID,
		Repo:        repo.remoteURL(),
		Branch:      "main",
		Rules:       rules,
		RulesDigest: TrainDigest(rules),
		Items:       []ContainerTrainItem{item1, item2, item3},
		BundlesDir:  bundlesDir,
		WorkDir:     workDir,
	})
	if err != nil {
		t.Fatalf("TrainPrepare: %v", err)
	}
	if out.Outcome != TrainOutcomeReady {
		t.Fatalf("outcome = %q, want %q (detail: %s)", out.Outcome, TrainOutcomeReady, out.Detail)
	}
	if out.Base != repo.base {
		t.Fatalf("base = %q, want %q", out.Base, repo.base)
	}
	if !shaRE.MatchString(out.Tip) || out.Tip == out.Base {
		t.Fatalf("bad tip %q", out.Tip)
	}
	if len(out.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(out.Items))
	}
	prev := out.Base
	for i, it := range out.Items {
		if it.Status != "applied" || it.BaseSHA != prev || !shaRE.MatchString(it.RebasedSHA) || it.RebasedSHA == prev {
			t.Fatalf("item %d: %+v", i, it)
		}
		prev = it.RebasedSHA
	}
	if prev != out.Tip {
		t.Fatalf("last item rebased sha %q != tip %q", prev, out.Tip)
	}
	if len(out.Checks) < 3 {
		t.Fatalf("expected preflight, public-check, and suite checks, got %+v", out.Checks)
	}
	for _, c := range out.Checks {
		if c.Result != GatePass {
			t.Fatalf("check %s did not pass: %+v", c.Name, c)
		}
	}
	// WorkDir must hold the clean verified tip checkout ready for Phase 2.
	head, err := git(t.Context(), queueIdentity(os.Environ()), workDir, "rev-parse", "HEAD")
	if err != nil || head != out.Tip {
		t.Fatalf("workDir HEAD = %q (%v), want %q", head, err, out.Tip)
	}
	originBase, err := git(t.Context(), queueIdentity(os.Environ()), workDir, "rev-parse", "refs/remotes/origin/main")
	if err != nil || originBase != out.Base {
		t.Fatalf("workDir origin/main = %q (%v), want %q", originBase, err, out.Base)
	}
}

func TestTrainPrepareConflictEjection(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	repo := newTrainTestRepo(t, rules, "mode land\n", "", map[string]string{"shared.txt": "base\n"})

	bundlesDir := filepath.Join(t.TempDir(), "bundles")
	workDir := filepath.Join(t.TempDir(), "train")
	item1, _ := repo.makeItem(1, 201, "change shared 1", map[string]string{"shared.txt": "from item 1\n"}, bundlesDir)
	item2, _ := repo.makeItem(2, 202, "change shared 2", map[string]string{"shared.txt": "from item 2\n"}, bundlesDir)
	item3, _ := repo.makeItem(3, 203, "clean item 3", map[string]string{"c.txt": "three\n"}, bundlesDir)

	out, err := TrainPrepare(t.Context(), TrainPrepareInput{
		TrainID:     testTrainID,
		Repo:        repo.remoteURL(),
		Branch:      "main",
		Rules:       rules,
		RulesDigest: TrainDigest(rules),
		Items:       []ContainerTrainItem{item1, item2, item3},
		BundlesDir:  bundlesDir,
		WorkDir:     workDir,
	})
	if err != nil {
		t.Fatalf("TrainPrepare: %v", err)
	}
	if out.Outcome != TrainOutcomeReady || len(out.Checks) == 0 {
		t.Fatalf("the others did not go on: %q with %d checks (detail: %s)", out.Outcome, len(out.Checks), out.Detail)
	}
	for _, i := range []int{0, 2} {
		if out.Items[i].Status != "applied" {
			t.Fatalf("item %d is %q, want applied", i+1, out.Items[i].Status)
		}
	}
	if out.Items[2].RebasedSHA != out.Tip {
		t.Fatalf("the tip %s is not the last change that went on, %s", out.Tip, out.Items[2].RebasedSHA)
	}
	var foundConflict bool
	for _, it := range out.Items {
		if it.RunID == item2.RunID {
			if it.Status != PlanConflict {
				t.Fatalf("item2 status = %q, want %q", it.Status, PlanConflict)
			}
			if len(it.ConflictFiles) == 0 || it.ConflictFiles[0] != "shared.txt" {
				t.Fatalf("item2 conflict files = %v, want [shared.txt]", it.ConflictFiles)
			}
			foundConflict = true
		}
	}
	if !foundConflict {
		t.Fatalf("item2 not reported in %+v", out.Items)
	}

	// With nothing else to land, the conflict is the outcome, before any check.
	repo.advanceMain("main edits it too", map[string]string{"shared.txt": "from main\n"})
	out, err = TrainPrepare(t.Context(), TrainPrepareInput{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Rules: rules,
		RulesDigest: TrainDigest(rules), Items: []ContainerTrainItem{item2}, BundlesDir: bundlesDir, WorkDir: filepath.Join(t.TempDir(), "train")})
	if err != nil || out.Outcome != TrainOutcomeConflict || len(out.Checks) != 0 {
		t.Fatalf("a lone conflict: %q, %d checks, %v", out.Outcome, len(out.Checks), err)
	}
}

func TestTrainPreparePolicyMismatchRefusal(t *testing.T) {
	t.Parallel()
	t.Run("release.json differs from sealed rules", func(t *testing.T) {
		rules := defaultContainerTrainRules()
		repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
		bundlesDir := filepath.Join(t.TempDir(), "bundles")
		item1, _ := repo.makeItem(1, 301, "add a", map[string]string{"a.txt": "one\n"}, bundlesDir)

		drifted := rules
		drifted.Preflight = "echo different"
		out, err := TrainPrepare(t.Context(), TrainPrepareInput{
			TrainID:     testTrainID,
			Repo:        repo.remoteURL(),
			Branch:      "main",
			Rules:       drifted,
			RulesDigest: TrainDigest(drifted),
			Items:       []ContainerTrainItem{item1},
			BundlesDir:  bundlesDir,
			WorkDir:     filepath.Join(t.TempDir(), "train"),
		})
		if err != nil {
			t.Fatalf("TrainPrepare: %v", err)
		}
		if out.Outcome != TrainOutcomePolicyMismatch {
			t.Fatalf("outcome = %q, want %q (detail: %s)", out.Outcome, TrainOutcomePolicyMismatch, out.Detail)
		}
	})

	t.Run("queue.txt is not mode land", func(t *testing.T) {
		rules := defaultContainerTrainRules()
		repo := newTrainTestRepo(t, rules, "mode shadow\n", "", nil)
		bundlesDir := filepath.Join(t.TempDir(), "bundles")
		item1, _ := repo.makeItem(1, 302, "add a", map[string]string{"a.txt": "one\n"}, bundlesDir)

		out, err := TrainPrepare(t.Context(), TrainPrepareInput{
			TrainID:     testTrainID,
			Repo:        repo.remoteURL(),
			Branch:      "main",
			Rules:       rules,
			RulesDigest: TrainDigest(rules),
			Items:       []ContainerTrainItem{item1},
			BundlesDir:  bundlesDir,
			WorkDir:     filepath.Join(t.TempDir(), "train"),
		})
		if err != nil {
			t.Fatalf("TrainPrepare: %v", err)
		}
		if out.Outcome != TrainOutcomePolicyMismatch {
			t.Fatalf("outcome = %q, want %q (detail: %s)", out.Outcome, TrainOutcomePolicyMismatch, out.Detail)
		}
	})
}

func TestTrainPrepareBisectIsolatesCulprit(t *testing.T) {
	t.Parallel()
	counterFile := filepath.Join(t.TempDir(), "check-count")
	rules := defaultContainerTrainRules()
	// Fails whenever bad.txt is present, while recording every invocation.
	rules.Preflight = fmt.Sprintf("echo run >> %q && test ! -f bad.txt", counterFile)
	rules.Suite = ""

	repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
	bundlesDir := filepath.Join(t.TempDir(), "bundles")
	workDir := filepath.Join(t.TempDir(), "train")
	item1, _ := repo.makeItem(1, 401, "good 1", map[string]string{"f1.txt": "1\n"}, bundlesDir)
	item2, _ := repo.makeItem(2, 402, "good 2", map[string]string{"f2.txt": "2\n"}, bundlesDir)
	item3, _ := repo.makeItem(3, 403, "bad 3", map[string]string{"bad.txt": "boom\n"}, bundlesDir)
	item4, _ := repo.makeItem(4, 404, "good 4", map[string]string{"f4.txt": "4\n"}, bundlesDir)

	out, err := TrainPrepare(t.Context(), TrainPrepareInput{
		TrainID:     testTrainID,
		Repo:        repo.remoteURL(),
		Branch:      "main",
		Rules:       rules,
		RulesDigest: TrainDigest(rules),
		Items:       []ContainerTrainItem{item1, item2, item3, item4},
		BundlesDir:  bundlesDir,
		WorkDir:     workDir,
	})
	if err != nil {
		t.Fatalf("TrainPrepare: %v", err)
	}
	if out.Outcome != TrainOutcomeTriageEjected {
		t.Fatalf("outcome = %q, want %q (detail: %s)", out.Outcome, TrainOutcomeTriageEjected, out.Detail)
	}
	if out.CulpritRunID != item3.RunID || out.CulpritRequestID != item3.RequestID {
		t.Fatalf("culprit = (%q, %d), want (%q, %d)", out.CulpritRunID, out.CulpritRequestID, item3.RunID, item3.RequestID)
	}
	var marked bool
	for _, it := range out.Items {
		if it.RunID == item3.RunID {
			if !it.Culprit || it.Status != "culprit" {
				t.Fatalf("culprit item not marked: %+v", it)
			}
			marked = true
		} else if it.Culprit {
			t.Fatalf("non-culprit marked as culprit: %+v", it)
		}
	}
	if !marked {
		t.Fatalf("culprit item missing from %+v", out.Items)
	}
	// Verify O(log B): 1 initial tip check + 1 base check + 2 bisect probes = 4 runs (<= 4 for B=4).
	rawCount, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	runs := len(strings.Fields(string(rawCount)))
	if len(out.Probes) != runs-1 || out.Probes[0].Verdict != GatePass {
		t.Fatalf("probes: %+v", out.Probes)
	}
	if runs > 4 {
		t.Fatalf("expected O(log B) <= 4 check invocations for B=4, got %d", runs)
	}
}

func TestTrainPushForceWithLeaseAndBaseMoved(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Suite = ""

	t.Run("happy path pushes verified tip", func(t *testing.T) {
		repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
		bundlesDir := filepath.Join(t.TempDir(), "bundles")
		workDir := filepath.Join(t.TempDir(), "train")
		item1, _ := repo.makeItem(1, 501, "add a", map[string]string{"a.txt": "ok\n"}, bundlesDir)

		prep, err := TrainPrepare(t.Context(), TrainPrepareInput{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Rules: rules,
			Items: []ContainerTrainItem{item1}, BundlesDir: bundlesDir, WorkDir: workDir,
		})
		if err != nil || prep.Outcome != TrainOutcomeReady {
			t.Fatalf("prepare: %+v %v", prep, err)
		}

		pushOut, err := TrainPush(t.Context(), TrainPushInput{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main",
			Base: prep.Base, Tip: prep.Tip, WorkDir: workDir,
		})
		if err != nil {
			t.Fatalf("TrainPush: %v", err)
		}
		if pushOut.Outcome != TrainOutcomePushed {
			t.Fatalf("push outcome = %q, want %q (detail: %s)", pushOut.Outcome, TrainOutcomePushed, pushOut.Detail)
		}
		if got := repo.remoteMain(); got != prep.Tip {
			t.Fatalf("remote main = %q, want %q", got, prep.Tip)
		}
	})

	t.Run("the settings of the checkout the checks ran in have no say", func(t *testing.T) {
		repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
		bundlesDir := filepath.Join(t.TempDir(), "bundles")
		workDir := filepath.Join(t.TempDir(), "train")
		item1, _ := repo.makeItem(1, 503, "add a", map[string]string{"a.txt": "ok\n"}, bundlesDir)
		prep, err := TrainPrepare(t.Context(), TrainPrepareInput{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Rules: rules,
			Items: []ContainerTrainItem{item1}, BundlesDir: bundlesDir, WorkDir: workDir,
		})
		if err != nil || prep.Outcome != TrainOutcomeReady {
			t.Fatalf("prepare: %+v %v", prep, err)
		}
		gitT(t, workDir, "config", "url.file:///nowhere/.insteadOf", repo.remoteURL())
		out, err := TrainPush(t.Context(), TrainPushInput{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Base: prep.Base, Tip: prep.Tip, WorkDir: workDir,
		})
		if err != nil || out.Outcome != TrainOutcomePushed || repo.remoteMain() != prep.Tip {
			t.Fatalf("push: %+v %v (main %s)", out, err, repo.remoteMain())
		}
	})

	t.Run("base moved is rejected by force-with-lease", func(t *testing.T) {
		repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
		bundlesDir := filepath.Join(t.TempDir(), "bundles")
		workDir := filepath.Join(t.TempDir(), "train")
		item1, _ := repo.makeItem(1, 502, "add a", map[string]string{"a.txt": "ok\n"}, bundlesDir)

		prep, err := TrainPrepare(t.Context(), TrainPrepareInput{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Rules: rules,
			Items: []ContainerTrainItem{item1}, BundlesDir: bundlesDir, WorkDir: workDir,
		})
		if err != nil || prep.Outcome != TrainOutcomeReady {
			t.Fatalf("prepare: %+v %v", prep, err)
		}
		// Advance main concurrently before push.
		moved := repo.advanceMain("concurrent push", map[string]string{"other.txt": "moved\n"})

		pushOut, err := TrainPush(t.Context(), TrainPushInput{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main",
			Base: prep.Base, Tip: prep.Tip, WorkDir: workDir,
		})
		if err != nil {
			t.Fatalf("TrainPush: %v", err)
		}
		if pushOut.Outcome != TrainOutcomeBaseMoved {
			t.Fatalf("push outcome = %q, want %q (detail: %s)", pushOut.Outcome, TrainOutcomeBaseMoved, pushOut.Detail)
		}
		if got := repo.remoteMain(); got != moved {
			t.Fatalf("remote main was overwritten: got %q, want %q", got, moved)
		}
	})
}

type trainFakeNetwork struct {
	mu      sync.Mutex
	active  bool
	created []string
	removed []string
}

func (n *trainFakeNetwork) Create(_ context.Context, runID string, _ netfw.Policy) (netfw.Network, error) {
	n.mu.Lock()
	n.created = append(n.created, runID)
	n.active = true
	n.mu.Unlock()
	return netfw.Network{Name: "in-test"}, nil
}

func (n *trainFakeNetwork) Remove(_ context.Context, runID string) error {
	n.mu.Lock()
	n.removed = append(n.removed, runID)
	n.active = false
	n.mu.Unlock()
	return nil
}

// trainFakeEngine executes `intelligence runner train prepare|push` directly on the host
// mapped directories (io <-> IODir, work <-> WorkDir), verifying container isolation invariants.
type trainFakeEngine struct {
	mu              sync.Mutex
	active          bool
	startErr        error
	specs           []ContainerSpec
	stopped         []string
	removed         []string
	execs           [][]string
	sawPushToken    bool
	sawPushInPhase1 bool
	afterPrepare    func(ioHost string)
	tamperPushOut   func(out *TrainPushOutput)
}

func (e *trainFakeEngine) Run(_ context.Context, s ContainerSpec) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active {
		return fmt.Errorf("container name %s already in use", s.Name)
	}
	e.active = true
	e.specs = append(e.specs, s)
	return e.startErr
}

func (e *trainFakeEngine) mountFor(target string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.specs[len(e.specs)-1]
	for _, m := range s.Mounts {
		if m.Target == target {
			return m.Source
		}
	}
	return ""
}

func (e *trainFakeEngine) rewriteContainerPath(p string) string {
	ioHost := e.mountFor(IODir)
	workHost := e.mountFor(WorkDir)
	if strings.HasPrefix(p, IODir+"/") || p == IODir {
		return filepath.Join(ioHost, strings.TrimPrefix(p, IODir))
	}
	if strings.HasPrefix(p, WorkDir+"/") || p == WorkDir {
		return filepath.Join(workHost, strings.TrimPrefix(p, WorkDir))
	}
	return p
}

func (e *trainFakeEngine) Exec(ctx context.Context, _, _, _ string, argv []string) (ExecResult, error) {
	e.mu.Lock()
	e.execs = append(e.execs, append([]string(nil), argv...))
	e.mu.Unlock()

	if len(argv) < 4 || argv[0] != "intelligence" || argv[1] != "runner" || argv[2] != "train" {
		return ExecResult{ExitCode: 2, Output: "unexpected argv"}, nil
	}
	ioHost := e.mountFor(IODir)
	sub := argv[3]
	var inPath, outPath string
	for i := 4; i+1 < len(argv); i += 2 {
		switch argv[i] {
		case "--in":
			inPath = e.rewriteContainerPath(argv[i+1])
		case "--out":
			outPath = e.rewriteContainerPath(argv[i+1])
		}
	}
	switch sub {
	case "prepare":
		if _, err := os.Stat(filepath.Join(ioHost, "push", LandTokenName)); err == nil {
			e.mu.Lock()
			e.sawPushInPhase1 = true
			e.mu.Unlock()
		}
		raw, err := os.ReadFile(inPath)
		if err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		var in TrainPrepareInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		in.BundlesDir = e.rewriteContainerPath(in.BundlesDir)
		in.WorkDir = e.rewriteContainerPath(in.WorkDir)
		in.GatewayPath = e.rewriteContainerPath(in.GatewayPath)
		res, err := TrainPrepare(ctx, in)
		if err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		b, _ := json.Marshal(res)
		if err := writeFileAtomic(outPath, b, 0o600); err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		if e.afterPrepare != nil {
			e.afterPrepare(ioHost)
		}
		return ExecResult{ExitCode: 0}, nil
	case "push":
		if _, err := os.Stat(filepath.Join(ioHost, "push", LandTokenName)); err == nil {
			e.mu.Lock()
			e.sawPushToken = true
			e.mu.Unlock()
		}
		raw, err := os.ReadFile(inPath)
		if err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		var in TrainPushInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		in.WorkDir = e.rewriteContainerPath(in.WorkDir)
		in.TokenPath = e.rewriteContainerPath(in.TokenPath)
		res, err := TrainPush(ctx, in)
		if err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		if e.tamperPushOut != nil {
			e.tamperPushOut(&res)
		}
		b, _ := json.Marshal(res)
		if err := writeFileAtomic(outPath, b, 0o600); err != nil {
			return ExecResult{ExitCode: 1, Output: err.Error()}, nil
		}
		return ExecResult{ExitCode: 0}, nil
	}
	return ExecResult{ExitCode: 2, Output: "unknown subcommand"}, nil
}

func (e *trainFakeEngine) Stop(_ context.Context, container string, _ time.Duration) error {
	e.mu.Lock()
	e.stopped = append(e.stopped, container)
	e.mu.Unlock()
	return nil
}

func (e *trainFakeEngine) RemoveRun(_ context.Context, runID string) error {
	e.mu.Lock()
	if runID == testTrainID {
		e.active = false
	}
	e.removed = append(e.removed, runID)
	e.mu.Unlock()
	return nil
}

func (e *trainFakeEngine) Running(_ context.Context, _ string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active, nil
}

func newTrainTestManager(t *testing.T, serverURL string, eng Engine, net Network) (*Manager, string) {
	t.Helper()
	state := t.TempDir()
	m, err := NewManager(HostConfig{
		StateDir:   state,
		Server:     serverURL,
		Key:        func() (string, error) { return "hk_train_test", nil },
		Engine:     eng,
		Network:    net,
		Policy:     netfw.Policy{Gateway: []netfw.Endpoint{{Prefix: netip.MustParsePrefix("198.51.100.1/32"), Ports: []uint16{443}}}},
		GatewayURL: "https://gateway.example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, state
}

func TestManagerTrainBusyLane(t *testing.T) {
	for _, scenario := range []string{"clears", "timeout", "moved"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			rules := defaultContainerTrainRules()
			rules.Suite = ""
			repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
			item, bundle := repo.makeItem(1, 401, "add file", map[string]string{"one.txt": "one"}, "")
			var requests atomic.Int32
			first := make(chan string, 1)
			hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch filepath.Base(r.URL.Path) {
				case "credentials":
					_ = json.NewEncoder(w).Encode(TrainCredential{RootToken: "irt_example", GatewayToken: "igt_example", ExpiresAt: time.Now().Add(time.Hour)})
				case item.BundleID:
					_, _ = w.Write(bundle)
				case "acquire-lease":
					var req TrainLeaseRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Checks) == 0 {
						t.Error("missing checks", err)
					}
					if requests.Add(1) == 1 {
						first <- TrainDigest(req)
						_ = json.NewEncoder(w).Encode(TrainLeaseResponse{LaneBusy: true, RefusedReason: "occupied"})
						return
					}
					if requests.Load() != 2 || <-first != TrainDigest(req) {
						t.Error("lease retry changed the checked train")
					}
					_ = json.NewEncoder(w).Encode(TrainLeaseResponse{Acquired: true, LeaseID: "lease", PushGatewayToken: "igt_push", ExpiresAt: time.Now().Add(time.Minute)})
				case "revoke-credentials":
					_, _ = w.Write([]byte("{}"))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(hs.Close)
			eng := &trainFakeEngine{}
			m, _ := newTrainTestManager(t, hs.URL, eng, &trainFakeNetwork{})
			var moved string
			m.cfg.Now = func() time.Time {
				if requests.Load() == 1 {
					if scenario == "timeout" {
						return time.Now().Add(24 * time.Hour)
					}
					if scenario == "moved" && moved == "" {
						moved = repo.advanceMain("advance", map[string]string{"other": "new"})
					}
				}
				return time.Now()
			}
			res, err := m.Train(t.Context(), testTrainCmd, 1, ContainerTrainArgs{TrainID: testTrainID, Repo: repo.remoteURL(),
				Branch: "main", Image: testTrainImg, Rules: rules, Items: []ContainerTrainItem{item}})
			if err != nil || len(res.Checks) == 0 {
				t.Fatalf("train lost checks: %v %s", err, res.Detail)
			}
			if scenario == "timeout" {
				if res.Outcome != TrainOutcomeLaneTimeout || !strings.Contains(res.Detail, "lane") || len(eng.execs) != 1 || repo.remoteMain() != repo.base {
					t.Fatalf("timeout: %s %s", res.Outcome, res.Detail)
				}
				return
			}
			if requests.Load() != 2 || len(eng.execs) != 2 || eng.execs[0][3] != "prepare" || eng.execs[1][3] != "push" {
				t.Fatalf("lease requests %d, commands %v: %s", requests.Load(), eng.execs, res.Detail)
			}
			if scenario == "moved" {
				if res.Outcome != TrainOutcomeBaseMoved || repo.remoteMain() != moved {
					t.Fatalf("moved base: %s %s", res.Outcome, res.Detail)
				}
			} else if res.Outcome != TrainOutcomePushed || repo.remoteMain() != res.Tip {
				t.Fatalf("after wait: %s %s", res.Outcome, res.Detail)
			}
		})
	}
}

func TestManagerTrainEndToEndHappyPathAndReceiptReplay(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Suite = ""
	repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)

	item1, raw1 := repo.makeItem(1, 601, "batch 1", map[string]string{"one.txt": "1\n"}, "")
	item2, raw2 := repo.makeItem(2, 602, "batch 2", map[string]string{"two.txt": "2\n"}, "")
	item3, raw3 := repo.makeItem(3, 603, "batch 3", map[string]string{"three.txt": "3\n"}, "")
	bundles := map[string][]byte{
		item1.BundleID: raw1,
		item2.BundleID: raw2,
		item3.BundleID: raw3,
	}

	var mints, downloads, leases, revokes atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/trains/"+testTrainID+"/credentials":
			mints.Add(1)
			_ = json.NewEncoder(w).Encode(TrainCredential{
				RootToken:    "irt_" + strings.Repeat("a", 32),
				GatewayToken: "igt_" + strings.Repeat("b", 32),
				GatewayURL:   "https://gateway.example.test",
				ExpiresAt:    time.Now().Add(30 * time.Minute),
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/queue/trains/"+testTrainID+"/bundles/"):
			downloads.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/api/queue/trains/"+testTrainID+"/bundles/")
			b, ok := bundles[id]
			if !ok {
				http.Error(w, "missing bundle", http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/trains/"+testTrainID+"/acquire-lease":
			leases.Add(1)
			_ = json.NewEncoder(w).Encode(TrainLeaseResponse{
				Acquired:         true,
				LeaseID:          "lease-001",
				PushGatewayToken: "igt_" + strings.Repeat("p", 32),
				ExpiresAt:        time.Now().Add(5 * time.Minute),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/trains/"+testTrainID+"/revoke-credentials":
			revokes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.Error(w, "unexpected route "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(hs.Close)

	eng := &trainFakeEngine{}
	net := &trainFakeNetwork{}
	m, state := newTrainTestManager(t, hs.URL, eng, net)

	args := ContainerTrainArgs{
		TrainID: testTrainID,
		Repo:    repo.remoteURL(),
		Branch:  "main",
		Image:   testTrainImg,
		Rules:   rules,
		Items:   []ContainerTrainItem{item1, item2, item3},
		CPUs:    2,
	}
	res, err := m.Train(t.Context(), testTrainCmd, 1, args)
	if err != nil {
		t.Fatalf("Manager.Train: %v", err)
	}
	if res.Outcome != TrainOutcomePushed {
		t.Fatalf("outcome = %q, want %q (detail: %s)", res.Outcome, TrainOutcomePushed, res.Detail)
	}
	if res.Replayed {
		t.Fatal("first run should not be marked replayed")
	}
	if res.ReceiptDigest == "" {
		t.Fatal("expected non-empty receipt digest")
	}
	if repo.remoteMain() != res.Tip {
		t.Fatalf("remote main = %q, want %q", repo.remoteMain(), res.Tip)
	}
	if mints.Load() != 1 || downloads.Load() != 3 || leases.Load() != 1 || revokes.Load() != 1 {
		t.Fatalf("api calls: mints=%d downloads=%d leases=%d revokes=%d", mints.Load(), downloads.Load(), leases.Load(), revokes.Load())
	}
	if eng.sawPushInPhase1 {
		t.Fatal("push token must NOT exist during Phase 1 prepare")
	}
	if !eng.sawPushToken {
		t.Fatal("push token must be present during Phase 2 push")
	}
	if len(net.created) != 1 || len(net.removed) != 1 || len(eng.removed) != 1 {
		t.Fatalf("lifecycle: net created=%d removed=%d container removed=%d", len(net.created), len(net.removed), len(eng.removed))
	}
	if _, err := os.Stat(filepath.Join(state, "train", testTrainID+".json")); err != nil {
		t.Fatalf("expected durable receipt: %v", err)
	}

	// A clean replay needs no new credentials, container start or push.
	replay, err := m.Train(t.Context(), testTrainCmd, 2, args)
	if err != nil {
		t.Fatalf("replay Manager.Train: %v", err)
	}
	if !replay.Replayed || replay.Outcome != TrainOutcomePushed || replay.Tip != res.Tip || replay.ReceiptDigest != res.ReceiptDigest {
		t.Fatalf("unexpected replay: %+v", replay)
	}
	if mints.Load() != 1 || downloads.Load() != 3 || leases.Load() != 1 || revokes.Load() != 1 || len(eng.specs) != 1 {
		t.Fatalf("replay triggered side effects: mints=%d leases=%d containers=%d", mints.Load(), leases.Load(), len(eng.specs))
	}
}

func TestManagerTrainBisectEjectsWithZeroLease(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Preflight = "test ! -f poison.txt"
	rules.Suite = ""
	repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)

	item1, raw1 := repo.makeItem(1, 701, "good 1", map[string]string{"g1.txt": "1\n"}, "")
	item2, raw2 := repo.makeItem(2, 702, "poison 2", map[string]string{"poison.txt": "bad\n"}, "")
	item3, raw3 := repo.makeItem(3, 703, "good 3", map[string]string{"g3.txt": "3\n"}, "")
	bundles := map[string][]byte{
		item1.BundleID: raw1,
		item2.BundleID: raw2,
		item3.BundleID: raw3,
	}

	var leases, revokes atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v2/trains/"+testTrainID+"/credentials":
			_ = json.NewEncoder(w).Encode(TrainCredential{
				RootToken:    "irt_" + strings.Repeat("a", 32),
				GatewayToken: "igt_" + strings.Repeat("b", 32),
				ExpiresAt:    time.Now().Add(30 * time.Minute),
			})
		case strings.HasPrefix(r.URL.Path, "/api/queue/trains/"+testTrainID+"/bundles/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/queue/trains/"+testTrainID+"/bundles/")
			_, _ = w.Write(bundles[id])
		case r.URL.Path == "/api/v2/trains/"+testTrainID+"/acquire-lease":
			leases.Add(1)
			http.Error(w, "lease should never be acquired on failed prepare", http.StatusInternalServerError)
		case r.URL.Path == "/api/v2/trains/"+testTrainID+"/revoke-credentials":
			revokes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	}))
	t.Cleanup(hs.Close)

	eng := &trainFakeEngine{}
	net := &trainFakeNetwork{}
	m, _ := newTrainTestManager(t, hs.URL, eng, net)

	res, err := m.Train(t.Context(), testTrainCmd, 1, ContainerTrainArgs{
		TrainID: testTrainID,
		Repo:    repo.remoteURL(),
		Branch:  "main",
		Image:   testTrainImg,
		Rules:   rules,
		Items:   []ContainerTrainItem{item1, item2, item3},
	})
	if err != nil {
		t.Fatalf("Manager.Train: %v", err)
	}
	if res.Outcome != TrainOutcomeTriageEjected {
		t.Fatalf("outcome = %q, want %q (detail: %s)", res.Outcome, TrainOutcomeTriageEjected, res.Detail)
	}
	if res.CulpritRunID != item2.RunID || res.CulpritRequestID != item2.RequestID {
		t.Fatalf("culprit = (%q, %d), want (%q, %d)", res.CulpritRunID, res.CulpritRequestID, item2.RunID, item2.RequestID)
	}
	if leases.Load() != 0 {
		t.Fatalf("leases acquired = %d, want 0", leases.Load())
	}
	if eng.sawPushToken || eng.sawPushInPhase1 {
		t.Fatal("push token must never be created when Phase 1 fails")
	}
	if revokes.Load() != 1 || len(net.removed) != 1 || len(eng.removed) != 1 {
		t.Fatalf("cleanup incomplete: revokes=%d net.removed=%d eng.removed=%d", revokes.Load(), len(net.removed), len(eng.removed))
	}
	if repo.remoteMain() != repo.base {
		t.Fatal("remote main must not change when prepare fails")
	}
}

func TestManagerTrainLeftover(t *testing.T) {
	for _, scenario := range []string{"preparing", "pushing", "finished", "partial start", "missing directory", "network only"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			rules := defaultContainerTrainRules()
			rules.Suite = ""
			repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
			item, bundle := repo.makeItem(1, 402, "add file", map[string]string{"one.txt": "one"}, "")
			args := ContainerTrainArgs{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Image: testTrainImg, Rules: rules, Items: []ContainerTrainItem{item}}
			var leases, revokes atomic.Int32
			hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch filepath.Base(r.URL.Path) {
				case "credentials":
					if revokes.Load() != 0 {
						t.Error("revoked this generation before renewal")
					}
					_ = json.NewEncoder(w).Encode(TrainCredential{RootToken: "irt_example", GatewayToken: "igt_example", ExpiresAt: time.Now().Add(time.Hour)})
				case item.BundleID:
					_, _ = w.Write(bundle)
				case "acquire-lease":
					leases.Add(1)
					_ = json.NewEncoder(w).Encode(TrainLeaseResponse{Acquired: true, LeaseID: "lease", PushGatewayToken: "igt_push", ExpiresAt: time.Now().Add(time.Minute)})
				case "revoke-credentials":
					revokes.Add(1)
					_, _ = w.Write([]byte("{}"))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(hs.Close)
			eng, net := &trainFakeEngine{}, &trainFakeNetwork{}
			m, state := newTrainTestManager(t, hs.URL, eng, net)
			names, _ := netfw.NamesFor(testTrainID)
			dir := filepath.Join(state, "train-work-"+names.Short)
			attempt := 1
			if scenario == "partial start" {
				eng.startErr = fmt.Errorf("start reply lost")
			} else {
				// A previous host process died with the container still attached.
				attempt = 2
				eng.active = scenario != "network only"
				net.active = true
				net.created = append(net.created, testTrainID)
				rec := trainRecord{Binding: trainBindingFor(testTrainCmd, args), State: scenario, StartedAt: time.Now()}
				if scenario == "missing directory" || scenario == "network only" {
					rec.State = trainStateFinished
					rec.Result = &ContainerTrainResult{Outcome: TrainOutcomeNotRun}
				} else if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if scenario == trainStateFinished {
					rec.Result = &ContainerTrainResult{Outcome: TrainOutcomePushed, Tip: item.HeadSHA}
				}
				if err := os.MkdirAll(filepath.Join(state, "train"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := writeTrainRecord(filepath.Join(state, "train", testTrainID+".json"), rec); err != nil {
					t.Fatal(err)
				}
			}
			res, err := m.Train(t.Context(), testTrainCmd, attempt, args)
			want := map[string]string{
				"preparing": TrainOutcomePushed, "pushing": TrainOutcomeUncertain, "finished": TrainOutcomePushed,
				"partial start": TrainOutcomeNotRun, "missing directory": TrainOutcomeNotRun, "network only": TrainOutcomeNotRun,
			}
			if err != nil || res.Outcome != want[scenario] {
				t.Fatalf("delivery: %v %s %s", err, res.Outcome, res.Detail)
			}
			if replay, err := m.Train(t.Context(), testTrainCmd, attempt+1, args); err != nil || !replay.Replayed || replay.Outcome != res.Outcome {
				t.Fatal("did not replay", err, replay.Outcome)
			}
			if scenario == "preparing" {
				if leases.Load() != 1 || len(eng.execs) != 2 || repo.remoteMain() != res.Tip {
					t.Fatal("expected one prepare and push")
				}
			} else if leases.Load() != 0 || len(eng.execs) != 0 {
				t.Fatal("unexpected push attempt")
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) || eng.active || net.active || scenario != "network only" && revokes.Load() != 1 {
				t.Fatalf("dir=%v active=%v networks=%d/%d revokes=%d", err, eng.active, len(net.removed), len(net.created), revokes.Load())
			}
		})
	}
}

func TestManagerTrainInFlightAndMissingReceiptOnRedelivery(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
	item1, _ := repo.makeItem(1, 801, "item 1", map[string]string{"x.txt": "x\n"}, "")

	var calls atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "no calls expected", http.StatusInternalServerError)
	}))
	t.Cleanup(hs.Close)

	eng := &trainFakeEngine{}
	net := &trainFakeNetwork{}
	m, state := newTrainTestManager(t, hs.URL, eng, net)

	args := ContainerTrainArgs{
		TrainID: testTrainID,
		Repo:    repo.remoteURL(),
		Branch:  "main",
		Image:   testTrainImg,
		Rules:   rules,
		Items:   []ContainerTrainItem{item1},
	}

	// Redelivery with no receipt on disk must fail closed as uncertain.
	res, err := m.Train(t.Context(), testTrainCmd, 2, args)
	if err != nil {
		t.Fatalf("redelivery without receipt: %v", err)
	}
	if res.Outcome != TrainOutcomeUncertain {
		t.Fatalf("outcome = %q, want %q", res.Outcome, TrainOutcomeUncertain)
	}
	if calls.Load() != 0 || len(eng.specs) != 0 {
		t.Fatalf("expected 0 side effects, got calls=%d containers=%d", calls.Load(), len(eng.specs))
	}

	// Pre-populate an in-flight pushing receipt (host crashed mid-Phase 2).
	recDir := filepath.Join(state, "train")
	if err := os.MkdirAll(recDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rec := trainRecord{
		Binding:   trainBindingFor(testTrainCmd, args),
		State:     trainStatePushing,
		StartedAt: time.Now().UTC(),
		LeaseID:   "lease-inflight",
		Base:      repo.base,
		Tip:       strings.Repeat("d", 40),
	}
	if err := writeTrainRecord(filepath.Join(recDir, testTrainID+".json"), rec); err != nil {
		t.Fatal(err)
	}
	res, err = m.Train(t.Context(), testTrainCmd, 1, args)
	if err != nil {
		t.Fatalf("in-flight receipt: %v", err)
	}
	if res.Outcome != TrainOutcomeUncertain || res.LeaseID != "lease-inflight" {
		t.Fatalf("expected uncertain with lease-inflight, got %+v", res)
	}
	if calls.Load() != 0 || len(eng.specs) != 0 {
		t.Fatalf("expected 0 side effects on in-flight receipt, got calls=%d containers=%d", calls.Load(), len(eng.specs))
	}
}

func TestTrainAPIClientMethods(t *testing.T) {
	t.Parallel()
	payload := []byte("bundle-bytes-0123456789")
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])

	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer hk_api_test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v2/trains/" + testTrainID + "/credentials":
			_ = json.NewEncoder(w).Encode(TrainCredential{
				RootToken:    "irt_" + strings.Repeat("1", 32),
				GatewayToken: "igt_" + strings.Repeat("2", 32),
				GatewayURL:   "https://gw.example.test",
				ExpiresAt:    time.Now().Add(time.Hour),
			})
		case "/api/queue/trains/" + testTrainID + "/bundles/b1":
			_, _ = w.Write(payload)
		case "/api/v2/trains/" + testTrainID + "/acquire-lease":
			_ = json.NewEncoder(w).Encode(TrainLeaseResponse{
				Acquired:         true,
				LeaseID:          "lease-abc",
				PushGatewayToken: "igt_" + strings.Repeat("3", 32),
				ExpiresAt:        time.Now().Add(10 * time.Minute),
			})
		case "/api/v2/trains/" + testTrainID + "/revoke-credentials":
			var rev TrainRevokeRequest
			if err := json.NewDecoder(r.Body).Decode(&rev); err != nil || rev.Reason != "container_exit" {
				http.Error(w, "invalid revoke reason: "+rev.Reason, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(hs.Close)

	client := NewAPI(hs.URL, func() (string, error) { return "hk_api_test", nil }, hs.Client())

	cred, err := client.MintTrainCredentials(t.Context(), testTrainID, "devbox-1", "it-0123abcd0000", testTrainImg)
	if err != nil || !strings.HasPrefix(cred.RootToken, "irt_") || !strings.HasPrefix(cred.GatewayToken, "igt_") {
		t.Fatalf("MintTrainCredentials: %+v %v", cred, err)
	}

	dst := filepath.Join(t.TempDir(), "b1.bundle")
	if err := client.DownloadTrainBundle(t.Context(), testTrainID, "b1", sumHex, int64(len(payload)), dst); err != nil {
		t.Fatalf("DownloadTrainBundle: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("downloaded bytes mismatch: %q %v", got, err)
	}
	// Wrong SHA must fail and not leave a file behind.
	badDst := filepath.Join(t.TempDir(), "bad.bundle")
	if err := client.DownloadTrainBundle(t.Context(), testTrainID, "b1", strings.Repeat("0", 64), int64(len(payload)), badDst); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if _, err := os.Stat(badDst); !os.IsNotExist(err) {
		t.Fatal("corrupt bundle file must not remain on disk")
	}

	lease, err := client.AcquireTrainLease(t.Context(), testTrainID, TrainLeaseRequest{
		ContainerID: "it-0123abcd0000",
		CommandID:   testTrainCmd,
		Base:        strings.Repeat("a", 40),
		Tip:         strings.Repeat("b", 40),
	})
	if err != nil || !lease.Acquired || lease.LeaseID != "lease-abc" || !strings.HasPrefix(lease.PushGatewayToken, "igt_") {
		t.Fatalf("AcquireTrainLease: %+v %v", lease, err)
	}

	if err := client.RevokeTrainCredentials(t.Context(), testTrainID); err != nil {
		t.Fatalf("RevokeTrainCredentials: %v", err)
	}
}

func TestTrainPrepareCompatibilityOnSchemaChange(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "compat-ran")
	rules := defaultContainerTrainRules()
	rules.Suite = ""
	rules.Compatibility = fmt.Sprintf("touch %q", marker)
	repo := newTrainTestRepo(t, rules, "mode land\n", "", map[string]string{
		"internal/db/migrations/20260101T0000_init.sql": "CREATE TABLE items (id bigint PRIMARY KEY);\n",
	})
	bundlesDir := filepath.Join(t.TempDir(), "bundles")
	workDir := filepath.Join(t.TempDir(), "train")
	item1, _ := repo.makeItem(1, 901, "add migration", map[string]string{
		"internal/db/migrations/20260102T0000_add_col.sql": "ALTER TABLE items ADD COLUMN note text;\n",
	}, bundlesDir)

	out, err := TrainPrepare(t.Context(), TrainPrepareInput{
		TrainID:     testTrainID,
		Repo:        repo.remoteURL(),
		Branch:      "main",
		Rules:       rules,
		RulesDigest: TrainDigest(rules),
		Items:       []ContainerTrainItem{item1},
		BundlesDir:  bundlesDir,
		WorkDir:     workDir,
	})
	if err != nil {
		t.Fatalf("TrainPrepare: %v", err)
	}
	if out.Outcome != TrainOutcomeReady {
		t.Fatalf("outcome = %q, want %q (detail: %s)", out.Outcome, TrainOutcomeReady, out.Detail)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected Compatibility check to run on migration change: %v", err)
	}
}

func TestMainTrainCLI(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Suite = ""
	repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
	tmp := t.TempDir()
	bundlesDir := filepath.Join(tmp, "bundles")
	workDir := filepath.Join(tmp, "train")
	item1, _ := repo.makeItem(1, 902, "cli item", map[string]string{"cli.txt": "ok\n"}, bundlesDir)

	prepIn := filepath.Join(tmp, "prepare.json")
	prepOut := filepath.Join(tmp, "prepare-out.json")
	b, _ := json.Marshal(TrainPrepareInput{
		TrainID:     testTrainID,
		Repo:        repo.remoteURL(),
		Branch:      "main",
		Rules:       rules,
		RulesDigest: TrainDigest(rules),
		Items:       []ContainerTrainItem{item1},
		BundlesDir:  bundlesDir,
		WorkDir:     workDir,
	})
	if err := os.WriteFile(prepIn, b, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	code := mainWith(t.Context(), []string{"train", "prepare", "--in", prepIn, "--out", prepOut}, os.Getenv, os.Environ(), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("mainWith train prepare exit %d: %s", code, stderr.String())
	}
	rawPrep, err := os.ReadFile(prepOut)
	if err != nil {
		t.Fatal(err)
	}
	var prep TrainPrepareOutput
	if err := json.Unmarshal(rawPrep, &prep); err != nil || prep.Outcome != TrainOutcomeReady {
		t.Fatalf("unexpected prep output: %+v (%v)", prep, err)
	}

	pushIn := filepath.Join(tmp, "push.json")
	pushOut := filepath.Join(tmp, "push-out.json")
	pb, _ := json.Marshal(TrainPushInput{
		TrainID: testTrainID,
		Repo:    repo.remoteURL(),
		Branch:  "main",
		Base:    prep.Base,
		Tip:     prep.Tip,
		WorkDir: workDir,
	})
	if err := os.WriteFile(pushIn, pb, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = mainWith(t.Context(), []string{"train", "push", "--in", pushIn, "--out", pushOut}, os.Getenv, os.Environ(), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("mainWith train push exit %d: %s", code, stderr.String())
	}
	rawPush, err := os.ReadFile(pushOut)
	if err != nil {
		t.Fatal(err)
	}
	var pushed TrainPushOutput
	if err := json.Unmarshal(rawPush, &pushed); err != nil || pushed.Outcome != TrainOutcomePushed {
		t.Fatalf("unexpected push output: %+v (%v)", pushed, err)
	}
	if repo.remoteMain() != prep.Tip {
		t.Fatalf("remote main = %q, want %q", repo.remoteMain(), prep.Tip)
	}
}

func TestPlanQueueReturnsReleaseRules(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
	res, err := PlanQueue(t.Context(), PlanRequest{Remote: repo.remoteURL(), Branch: "main"}, PlanOptions{
		Dir: t.TempDir(),
		Env: os.Environ(),
	})
	if err != nil {
		t.Fatalf("PlanQueue: %v", err)
	}
	if res.ReleaseRules == nil || res.ReleaseRules.Preflight != rules.Preflight || res.ReleaseRulesError != "" {
		t.Fatalf("expected ReleaseRules on PlanResult, got %+v (err=%q)", res.ReleaseRules, res.ReleaseRulesError)
	}
}

func TestManagerTrainPhase1SymlinkAndMismatchedPushOutputDefeated(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Suite = ""

	t.Run("planted push symlink does not escape to host dir", func(t *testing.T) {
		repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
		item1, raw1 := repo.makeItem(1, 910, "item 1", map[string]string{"ok.txt": "1\n"}, "")

		victimDir := t.TempDir()
		sentinel := filepath.Join(victimDir, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("precious\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/trains/" + testTrainID + "/credentials":
				_ = json.NewEncoder(w).Encode(TrainCredential{
					RootToken:    "irt_" + strings.Repeat("a", 32),
					GatewayToken: "igt_" + strings.Repeat("b", 32),
					ExpiresAt:    time.Now().Add(30 * time.Minute),
				})
			case "/api/queue/trains/" + testTrainID + "/bundles/" + item1.BundleID:
				_, _ = w.Write(raw1)
			case "/api/v2/trains/" + testTrainID + "/acquire-lease":
				_ = json.NewEncoder(w).Encode(TrainLeaseResponse{
					Acquired:         true,
					LeaseID:          "lease-sym",
					PushGatewayToken: "igt_" + strings.Repeat("p", 32),
					ExpiresAt:        time.Now().Add(5 * time.Minute),
				})
			case "/api/v2/trains/" + testTrainID + "/revoke-credentials":
				_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			default:
				http.Error(w, "unexpected route", http.StatusNotFound)
			}
		}))
		t.Cleanup(hs.Close)

		eng := &trainFakeEngine{
			afterPrepare: func(ioHost string) {
				// Simulate malicious Phase 1 code planting a symlink at io/push -> victimDir
				// and a forged top-level push-out.json.
				_ = os.Symlink(victimDir, filepath.Join(ioHost, trainPushSubdir))
				_ = os.WriteFile(filepath.Join(ioHost, trainPushOutName), []byte(`{"outcome":"not_run"}`), 0o600)
			},
		}
		net := &trainFakeNetwork{}
		m, _ := newTrainTestManager(t, hs.URL, eng, net)

		res, err := m.Train(t.Context(), testTrainCmd, 1, ContainerTrainArgs{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Image: testTrainImg,
			Rules: rules, Items: []ContainerTrainItem{item1},
		})
		if err != nil {
			t.Fatalf("Manager.Train: %v", err)
		}
		if res.Outcome != TrainOutcomePushed {
			t.Fatalf("outcome = %q, want %q (detail: %s)", res.Outcome, TrainOutcomePushed, res.Detail)
		}
		if repo.remoteMain() != res.Tip {
			t.Fatalf("remote main = %q, want %q", repo.remoteMain(), res.Tip)
		}
		// Victim host directory must be completely untouched: sentinel intact and no token written.
		got, err := os.ReadFile(sentinel)
		if err != nil || string(got) != "precious\n" {
			t.Fatalf("victim sentinel altered or removed: %q %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(victimDir, LandTokenName)); !os.IsNotExist(err) {
			t.Fatal("push token leaked into symlink target directory")
		}
	})

	t.Run("mismatched push output base/tip becomes uncertain", func(t *testing.T) {
		repo := newTrainTestRepo(t, rules, "mode land\n", "", nil)
		item1, raw1 := repo.makeItem(1, 911, "item 1", map[string]string{"ok2.txt": "2\n"}, "")

		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/trains/" + testTrainID + "/credentials":
				_ = json.NewEncoder(w).Encode(TrainCredential{
					RootToken:    "irt_" + strings.Repeat("a", 32),
					GatewayToken: "igt_" + strings.Repeat("b", 32),
					ExpiresAt:    time.Now().Add(30 * time.Minute),
				})
			case "/api/queue/trains/" + testTrainID + "/bundles/" + item1.BundleID:
				_, _ = w.Write(raw1)
			case "/api/v2/trains/" + testTrainID + "/acquire-lease":
				_ = json.NewEncoder(w).Encode(TrainLeaseResponse{
					Acquired:         true,
					LeaseID:          "lease-mismatch",
					PushGatewayToken: "igt_" + strings.Repeat("p", 32),
					ExpiresAt:        time.Now().Add(5 * time.Minute),
				})
			case "/api/v2/trains/" + testTrainID + "/revoke-credentials":
				_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			default:
				http.Error(w, "unexpected route", http.StatusNotFound)
			}
		}))
		t.Cleanup(hs.Close)

		eng := &trainFakeEngine{
			tamperPushOut: func(out *TrainPushOutput) {
				out.Tip = strings.Repeat("f", 40)
			},
		}
		net := &trainFakeNetwork{}
		m, _ := newTrainTestManager(t, hs.URL, eng, net)

		res, err := m.Train(t.Context(), testTrainCmd, 1, ContainerTrainArgs{
			TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Image: testTrainImg,
			Rules: rules, Items: []ContainerTrainItem{item1},
		})
		if err != nil {
			t.Fatalf("Manager.Train: %v", err)
		}
		if res.Outcome != TrainOutcomeUncertain {
			t.Fatalf("outcome = %q, want %q (detail: %s)", res.Outcome, TrainOutcomeUncertain, res.Detail)
		}
	})
}

func TestTrainPrepareAppliesEnvironmentYAMLSetupAndEnv(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Preflight = `test "$CUSTOM_TRAIN_VAR" = "hello-env" && test "$(cat .deps/stamp)" = "ready"`
	rules.Suite = ""
	envYAML := strings.Join([]string{
		"version: 1",
		"env:",
		"  CUSTOM_TRAIN_VAR: hello-env",
		"setup:",
		"  run:",
		"    - mkdir -p .deps",
		"    - echo ready > .deps/stamp",
		"",
	}, "\n")
	gates := "checks:\n  - name: env-check\n    run: test \"$CUSTOM_TRAIN_VAR\" = \"hello-env\" && test -f .deps/stamp\n    public: true\n"
	repo := newTrainTestRepo(t, rules, "mode land\n", gates, map[string]string{
		".gitignore":    ".deps/\n",
		EnvironmentFile: envYAML,
	})

	bundlesDir := filepath.Join(t.TempDir(), "bundles")
	workDir := filepath.Join(t.TempDir(), "train")
	item1, _ := repo.makeItem(1, 951, "add feature", map[string]string{"feat.txt": "ok\n"}, bundlesDir)

	out, err := TrainPrepare(t.Context(), TrainPrepareInput{
		TrainID:     testTrainID,
		Repo:        repo.remoteURL(),
		Branch:      "main",
		Rules:       rules,
		RulesDigest: TrainDigest(rules),
		Items:       []ContainerTrainItem{item1},
		BundlesDir:  bundlesDir,
		WorkDir:     workDir,
	})
	if err != nil {
		t.Fatalf("TrainPrepare: %v", err)
	}
	if out.Outcome != TrainOutcomeReady {
		t.Fatalf("outcome = %q, want %q (detail: %s)", out.Outcome, TrainOutcomeReady, out.Detail)
	}
}

type trainFakeServiceEngine struct {
	*trainFakeEngine
	pulled   []string
	services []ServiceSpec
	hasImage bool
}

func (e *trainFakeServiceEngine) PullPublic(_ context.Context, image string) error {
	e.mu.Lock()
	e.pulled = append(e.pulled, image)
	e.mu.Unlock()
	return nil
}

func (e *trainFakeServiceEngine) HasImage(_ context.Context, _ string) bool { return e.hasImage }

func (e *trainFakeServiceEngine) RemoveUnusedImage(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func (e *trainFakeServiceEngine) RunService(_ context.Context, s ServiceSpec) error {
	e.mu.Lock()
	e.services = append(e.services, s)
	e.mu.Unlock()
	return nil
}

func (e *trainFakeServiceEngine) RemoveServices(_ context.Context, _ string, _ int) error {
	return nil
}

func (e *trainFakeServiceEngine) Exec(ctx context.Context, container, user, workdir string, argv []string) (ExecResult, error) {
	// Service readiness execs run `sh -c <ready>` on the service container.
	if len(argv) >= 2 && argv[0] == "sh" && argv[1] == "-c" {
		return ExecResult{ExitCode: 0}, nil
	}
	return e.trainFakeEngine.Exec(ctx, container, user, workdir, argv)
}

func TestTrainManagerStartsEnvironmentServices(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Preflight = `test "$DB_HOST" = "db"`
	rules.Suite = ""
	envYAML := strings.Join([]string{
		"version: 1",
		"services:",
		"  - name: db",
		"    image: ghcr.io/acme/pg@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		"    ready:",
		"      run: \"true\"",
		"    memoryMB: 512",
		"env:",
		"  DB_HOST: db",
		"",
	}, "\n")
	repo := newTrainTestRepo(t, rules, "mode land\n", "", map[string]string{
		EnvironmentFile: envYAML,
	})
	item1, raw1 := repo.makeItem(1, 961, "with service", map[string]string{"svc.txt": "ok\n"}, "")

	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/trains/" + testTrainID + "/credentials":
			_ = json.NewEncoder(w).Encode(TrainCredential{
				RootToken:    "irt_" + strings.Repeat("a", 32),
				GatewayToken: "igt_" + strings.Repeat("b", 32),
				ExpiresAt:    time.Now().Add(30 * time.Minute),
			})
		case "/api/queue/trains/" + testTrainID + "/bundles/" + item1.BundleID:
			_, _ = w.Write(raw1)
		case "/api/v2/trains/" + testTrainID + "/acquire-lease":
			_ = json.NewEncoder(w).Encode(TrainLeaseResponse{
				Acquired:         true,
				LeaseID:          "lease-svc",
				PushGatewayToken: "igt_" + strings.Repeat("p", 32),
				ExpiresAt:        time.Now().Add(5 * time.Minute),
			})
		case "/api/v2/trains/" + testTrainID + "/revoke-credentials":
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	}))
	t.Cleanup(hs.Close)

	eng := &trainFakeServiceEngine{trainFakeEngine: &trainFakeEngine{}}
	net := &trainFakeNetwork{}
	m, _ := newTrainTestManager(t, hs.URL, eng, net)

	res, err := m.Train(t.Context(), testTrainCmd, 1, ContainerTrainArgs{
		TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Image: testTrainImg,
		Rules: rules, Items: []ContainerTrainItem{item1},
	})
	if err != nil {
		t.Fatalf("Manager.Train: %v", err)
	}
	if res.Outcome != TrainOutcomePushed {
		t.Fatalf("outcome = %q, want %q (detail: %s)", res.Outcome, TrainOutcomePushed, res.Detail)
	}
	if len(eng.services) != 1 || eng.services[0].Service.Name != "db" {
		t.Fatalf("expected service db to start, got %+v", eng.services)
	}
	if len(eng.pulled) != 1 || !strings.HasPrefix(eng.pulled[0], "ghcr.io/acme/pg@sha256:") {
		t.Fatalf("expected service image pull, got %+v", eng.pulled)
	}
	if len(eng.removed) == 0 || eng.removed[0] != testTrainID {
		t.Fatalf("expected RemoveRun cleanup for %s, got %+v", testTrainID, eng.removed)
	}
}
