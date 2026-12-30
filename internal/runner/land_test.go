package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
)

// landRig is a fake remote (a bare repository) and a run's clone of it.
type landRig struct {
	t      *testing.T
	remote string // the bare repository's path
	clone  string // the run's checkout
	other  string // someone else's clone, to move main
}

const landGates = "checks:\n" +
	"  - {name: readme, run: test -f README.md}\n" +
	"  - {name: public, run: 'test -n \"$INTELLIGENCE_LAND_RANGE\" || exit 0; ! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n"

func newLandRig(t *testing.T, gates string) *landRig {
	t.Helper()
	root, err := os.MkdirTemp("", "land") // t.TempDir has the test's name, and a # in it ends a file URL
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
	gitT(t, root, "init", "-q", "--template="+gittest.Template(t), "-b", "main", src)
	files := map[string]string{"README.md": "hello\n"}
	if gates != "" {
		files[GatesFile] = gates
	}
	for name, body := range files {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(src, name)), 0o755)
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "first")
	gitT(t, root, "clone", "-q", "--template="+gittest.Template(t), "--bare", src, bare)
	g := &landRig{t: t, remote: bare, clone: filepath.Join(root, "run"), other: filepath.Join(root, "other")}
	gitT(t, root, "clone", "-q", "--template="+gittest.Template(t), bare, g.clone)
	gitT(t, root, "clone", "-q", "--template="+gittest.Template(t), bare, g.other)
	return g
}

// commit writes files in dir and commits them, returning the commit.
func (g *landRig) commit(dir, msg string, files map[string]string) string {
	g.t.Helper()
	for name, body := range files {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	gitT(g.t, dir, "add", ".")
	gitT(g.t, dir, "commit", "-q", "-m", msg)
	return gitT(g.t, dir, "rev-parse", "HEAD")
}

// moveMain lands a commit on the remote's main from the other clone.
func (g *landRig) moveMain(msg string, files map[string]string) string {
	g.t.Helper()
	gitT(g.t, g.other, "pull", "-q", "--rebase", "origin", "main")
	sha := g.commit(g.other, msg, files)
	gitT(g.t, g.other, "push", "-q", "origin", "HEAD:main")
	return sha
}

func (g *landRig) remoteMain() string {
	g.t.Helper()
	return gitT(g.t, g.remote, "rev-parse", "refs/heads/main")
}

func (g *landRig) env() []string {
	return append(gateEnv(g.t), "GIT_COMMITTER_NAME=Run", "GIT_COMMITTER_EMAIL=run@example.com")
}

func (g *landRig) land(sha, attested string, tweak func(*LandOptions)) LandResult {
	g.t.Helper()
	return g.landEnv(sha, attested, g.env(), tweak)
}

// landEnv is land with env as the runner's environment.
func (g *landRig) landEnv(sha, attested string, env []string, tweak func(*LandOptions)) LandResult {
	g.t.Helper()
	o := LandOptions{Origin: "file://" + g.remote, Sha: sha, Attested: attested, Branch: "main", Scratch: filepath.Join(g.t.TempDir(), "land"), Sleep: func(time.Duration) {}}
	if tweak != nil {
		tweak(&o)
	}
	res, err := RunLand(context.Background(), env, g.clone, o)
	if err != nil {
		g.t.Fatalf("RunLand: %v", err)
	}
	return res
}

func checkResults(res LandResult) string {
	var out []string
	for _, c := range res.Checks {
		out = append(out, c.Name+":"+c.Result)
	}
	return strings.Join(out, ",")
}

// Exercise the shipped commands with small stand-ins in a real gate and land.
func TestRepositoryGateAndLandChecks(t *testing.T) {
	t.Parallel()
	gates, err := os.ReadFile("../../" + GatesFile)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "make"), []byte("#!/bin/sh\ntest \"$*\" = lint-go\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, message, want, outcome string
		move                         bool
	}{
		{"same tree", "change", "preflight:pass", LandLanded, false},
		{"changed tree", "change", "lint-go:pass,preflight:pass", LandLanded, true},
		{"private range", "PRIVATE note", "preflight:fail", LandPublicFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newLandRig(t, string(gates))
			dir := filepath.Join(g.clone, "scripts")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			const script = `#!/bin/sh
set -e
test "$1" = -fetch=false
test -n "$INTELLIGENCE_LAND_RANGE" || exit 0
test "$INTELLIGENCE_LAND_RANGE" = "$INTELLIGENCE_LAND_BASE..$(git rev-parse HEAD)"
messages=$(git log --format=%B "$INTELLIGENCE_LAND_RANGE")
case "$messages" in *PRIVATE*) exit 1 ;; esac
`
			if err := os.WriteFile(filepath.Join(dir, "preflight"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			sha := g.commit(g.clone, tc.message, nil)
			env := withEnv(withoutEnv(g.env(), "INTELLIGENCE_LAND_RANGE"), "PATH="+bin+":"+os.Getenv("PATH"))
			gate, err := RunGates(t.Context(), env, g.clone, sha, filepath.Join(t.TempDir(), "gate"))
			if err != nil || !gate.Passed() || outcomes(gate.Checks) != "preflight:pass,lint-go:pass" {
				t.Fatalf("gate: %+v %v", gate, err)
			}
			if tc.move {
				g.moveMain("other change", map[string]string{"other.txt": "new\n"})
			}
			before := g.remoteMain()
			res := g.landEnv(sha, gate.Head, env, nil)
			if res.Outcome != tc.outcome || res.Rechecked != tc.move || checkResults(res) != tc.want {
				t.Fatalf("land: %+v", res)
			}
			if tc.outcome == LandPublicFailed && (res.Pushed || g.remoteMain() != before) {
				t.Fatal("pushed a private range")
			}
		})
	}
}

// Main moved since the run's commit was checked: the runner rebases the commit on the new main,
// runs the required checks again (the tree is not the one they passed on), runs the public check on
// the rebased range, and pushes the rebased commit to main without a force.
func TestRunLandRebasesRechecksAndPushes(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	moved := g.moveMain("add b", map[string]string{"b.txt": "b\n"})

	res := g.land(sha, sha, nil)
	if res.Outcome != LandLanded || res.Attempts != 1 || !res.Rechecked {
		t.Fatalf("land: %+v", res)
	}
	if res.Base != moved || res.Landed == sha || res.Landed != g.remoteMain() {
		t.Fatalf("landed %s on base %s; remote main %s (asked %s, moved %s)", res.Landed, res.Base, g.remoteMain(), sha, moved)
	}
	if got := checkResults(res); got != "readme:pass,public:pass" {
		t.Fatalf("checks %q", got)
	}
	if parent := gitT(t, g.remote, "rev-parse", res.Landed+"^"); parent != moved {
		t.Fatalf("landed commit's parent %s, want main's %s", parent, moved)
	}
	if files := gitT(t, g.remote, "ls-tree", "--name-only", "main"); !strings.Contains(files, "a.txt") || !strings.Contains(files, "b.txt") {
		t.Fatalf("main has %q", files)
	}
	if head := gitT(t, g.clone, "rev-parse", "HEAD"); head != sha {
		t.Fatalf("the run's checkout moved to %s", head)
	}
	if res.Range != moved+".."+res.Landed {
		t.Fatalf("range %q", res.Range)
	}
}

// A commit main already has as its base needs no rebase: with its tree attested it lands as it
// is, with no recheck; with no attestation the checks run first.
func TestRunLandFastForward(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	res := g.land(sha, sha, nil)
	if res.Outcome != LandLanded || res.Landed != sha || res.Rechecked || g.remoteMain() != sha {
		t.Fatalf("land: %+v (remote %s)", res, g.remoteMain())
	}
	if got := checkResults(res); got != "public:pass" {
		t.Fatalf("checks %q: only the public check runs on an attested tree", got)
	}

	g2 := newLandRig(t, landGates)
	sha2 := g2.commit(g2.clone, "add a", map[string]string{"a.txt": "a\n"})
	res = g2.land(sha2, "", nil)
	if res.Outcome != LandLanded || !res.Rechecked || checkResults(res) != "readme:pass,public:pass" {
		t.Fatalf("unattested land: %+v", res)
	}
}

// A rebase that conflicts lands nothing: the result names the conflicted files and holds the
// conflict, and the checkout and the remote are as they were.
func TestRunLandConflict(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "reword readme", map[string]string{"README.md": "hello from the run\n"})
	moved := g.moveMain("reword readme too", map[string]string{"README.md": "hello from main\n"})

	res := g.land(sha, sha, nil)
	if res.Outcome != LandConflict || res.Landed != "" || g.remoteMain() != moved {
		t.Fatalf("land: %+v", res)
	}
	for _, want := range []string{"README.md", "<<<<<<<", "hello from main", "hello from the run"} {
		if !strings.Contains(res.Conflict, want) {
			t.Errorf("conflict text lacks %q:\n%s", want, res.Conflict)
		}
	}
	if head := gitT(t, g.clone, "rev-parse", "HEAD"); head != sha {
		t.Fatalf("the checkout moved to %s", head)
	}
	if st := gitT(t, g.clone, "status", "--porcelain"); st != "" {
		t.Fatalf("the checkout is dirty: %q", st)
	}
}

// Main moving between the rebase and the push rejects the push: the runner fetches, rebases and
// checks again, and pushes on the next try.
func TestRunLandRetriesWhenMainMoves(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	var sleeps []time.Duration
	var moved string
	res := g.land(sha, sha, func(o *LandOptions) {
		o.Sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		o.beforePush = func(attempt int, _ string) {
			if attempt == 1 {
				moved = g.moveMain("add c", map[string]string{"c.txt": "c\n"})
			}
		}
	})
	if res.Outcome != LandLanded || res.Attempts != 2 || len(sleeps) != 1 || sleeps[0] <= 0 {
		t.Fatalf("land: %+v, sleeps %v", res, sleeps)
	}
	if res.Base != moved || g.remoteMain() != res.Landed {
		t.Fatalf("landed %s on %s; remote %s; moved %s", res.Landed, res.Base, g.remoteMain(), moved)
	}

	// Main moving on every try: it gives up after the tries, with nothing forced.
	g2 := newLandRig(t, landGates)
	sha2 := g2.commit(g2.clone, "add a", map[string]string{"a.txt": "a\n"})
	n := 0
	res = g2.land(sha2, sha2, func(o *LandOptions) {
		o.Tries = 3
		o.beforePush = func(int, string) { n++; g2.moveMain("busy", map[string]string{"busy.txt": strings.Repeat("x", n)}) }
	})
	if res.Outcome != LandPushFailed || res.Attempts != 3 || !strings.Contains(res.Detail, "main moved") {
		t.Fatalf("busy main: %+v", res)
	}
}

// After a rebase, a failing required check or a failing public check on the rebased range lands
// nothing and says which.
func TestRunLandFailingChecks(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("drop the readme", map[string]string{"README.md": ""})
	gitT(t, g.other, "rm", "-q", "README.md")
	gitT(t, g.other, "commit", "-q", "-m", "really drop it")
	gitT(t, g.other, "push", "-q", "origin", "HEAD:main")
	moved := g.remoteMain()
	res := g.land(sha, sha, nil)
	if res.Outcome != LandChecksFailed || g.remoteMain() != moved || !strings.Contains(checkResults(res), "readme:fail") {
		t.Fatalf("land: %+v", res)
	}

	g2 := newLandRig(t, landGates)
	sha2 := g2.commit(g2.clone, "PRIVATE note", map[string]string{"a.txt": "a\n"})
	before := g2.remoteMain()
	res = g2.land(sha2, sha2, nil)
	if res.Outcome != LandPublicFailed || g2.remoteMain() != before || checkResults(res) != "public:fail" {
		t.Fatalf("public: %+v", res)
	}
}

// With rebase_recheck: disjoint, a rebase that only brought in commits touching other paths than
// the change does not run the checks again; one touching the change's paths does.
func TestRunLandDisjointRecheck(t *testing.T) {
	t.Parallel()
	gates := "rebase_recheck: disjoint\n" + landGates
	g := newLandRig(t, gates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	res := g.land(sha, sha, nil)
	if res.Outcome != LandLanded || res.Rechecked || !strings.Contains(res.RecheckSkipped, "disjoint") {
		t.Fatalf("disjoint: %+v", res)
	}

	g2 := newLandRig(t, gates)
	sha2 := g2.commit(g2.clone, "add a", map[string]string{"a.txt": "a\n", "shared.txt": "1\n"})
	g2.moveMain("touch shared", map[string]string{"shared.txt": "1\n", "c.txt": "c\n"})
	res = g2.land(sha2, sha2, nil)
	if res.Outcome != LandLanded || !res.Rechecked {
		t.Fatalf("overlapping: %+v", res)
	}
}

func TestParseGatesConfig(t *testing.T) {
	t.Parallel()
	cfg, err := ParseGatesConfig([]byte("rebase_recheck: disjoint\nchecks:\n  - {name: public, run: make preflight, public: true}\n"))
	if err != nil || cfg.RebaseRecheck != RecheckDisjoint || len(cfg.Checks) != 1 || !cfg.Checks[0].Public {
		t.Fatalf("%+v %v", cfg, err)
	}
	cfg, err = ParseGatesConfig([]byte("checks:\n  - {name: test, run: make test}\n"))
	if err != nil || cfg.RebaseRecheck != RecheckAlways || cfg.Checks[0].Public {
		t.Fatalf("%+v %v", cfg, err)
	}
	for _, bad := range []string{
		"rebase_recheck: sometimes\nchecks:\n  - {name: test, run: make test}\n",
		"rebase_recheck: disjoint\nrebase_recheck: always\nchecks:\n  - {name: test, run: make test}\n",
		"checks:\n  - {name: test, run: make test, public: maybe}\n",
	} {
		if _, err := ParseGatesConfig([]byte(bad)); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
}

// A land that changes the environment file needs a passing try of its commit: of this very file, as
// it is once rebased. Removing the file, or leaving it alone, needs none.
func TestRunLandNeedsATryOfAChangedEnvironment(t *testing.T) {
	t.Parallel()
	one, two := "version: 1\ncheck: 'true'\n", "version: 1\ncheck: test -f README.md\n"
	tried := func(source string) func(*LandOptions) {
		return func(o *LandOptions) { o.Environment = EnvironmentFingerprint(source) }
	}
	g := newLandRig(t, landGates)
	refused := func(sha, want string, tweak func(*LandOptions)) {
		t.Helper()
		before := g.remoteMain()
		if res := g.land(sha, "", tweak); res.Outcome != LandNotRun || !strings.Contains(res.Detail, want) || res.Pushed || len(res.Checks) != 0 ||
			LandEvidenceProblem(res) != "" || g.remoteMain() != before {
			t.Fatalf("land %+v, want refused for %q", res, want)
		}
	}
	landed := func(sha string, tweak func(*LandOptions)) {
		t.Helper()
		if res := g.land(sha, "", tweak); res.Outcome != LandLanded {
			t.Fatalf("land %+v", res)
		}
	}
	sha := g.commit(g.clone, "add it", map[string]string{EnvironmentFile: one})
	refused(sha, RunTheTryFirst+": it changes "+EnvironmentFile+", and no passing try of "+short(sha), nil)
	refused(sha, "is not the file that passed", tried(two))
	// A replacement ref shows the runner another tree than the push would send.
	tree := gitT(t, g.clone, "rev-parse", sha+"^{tree}")
	gitT(t, g.clone, "replace", tree, gitT(t, g.clone, "rev-parse", sha+"~1^{tree}"))
	refused(sha, "no passing try", nil)
	gitT(t, g.clone, "replace", "-d", tree)
	landed(sha, func(o *LandOptions) { tried(one)(o); o.Signoff, o.Checked = signoffNotNeeded, g.ownPassed(sha) })
	// Someone else's change of the file is not this land's.
	next := g.commit(g.clone, "other work", map[string]string{"a.txt": "a\n"})
	g.moveMain("their file", map[string]string{EnvironmentFile: two})
	landed(next, nil)
	// The base branch changed the file too: what would land was never tried.
	gitT(t, g.clone, "reset", "-q", "--hard", "origin/main")
	long := "version: 1\ncheck: 'true'\n#\n#\n#\n#\n#\n#\nenv: {A: a}\n"
	g.moveMain("long", map[string]string{EnvironmentFile: long})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	ours := strings.Replace(long, "'true'", "test -f README.md", 1)
	both := g.commit(g.clone, "our end", map[string]string{EnvironmentFile: ours})
	g.moveMain("their end", map[string]string{EnvironmentFile: strings.Replace(long, "A: a", "A: b", 1)})
	refused(both, "a commit no try has passed", tried(ours))
	landed(both, func(o *LandOptions) { o.Environment = landAnyEnvironment }) // a revert
	gitT(t, g.clone, "reset", "-q", "--hard", "origin/main")
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	gitT(t, g.clone, "rm", "-q", EnvironmentFile)
	landed(g.commit(g.clone, "remove it", nil), func(o *LandOptions) { o.Signoff = signoffNotNeeded })
}

// The base branch changes only a script the setup runs, and the file stays word for word: what the
// land would push is a commit no try has passed, until the rebased one has.
func TestRunLandNeedsATryOfTheRebasedCommit(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	file := "version: 1\nsetup: [sh ./setup.sh]\n"
	tried := func(o *LandOptions) { o.Environment = EnvironmentFingerprint(file) }
	sha := g.commit(g.clone, "add it", map[string]string{EnvironmentFile: file})
	main := g.moveMain("another setup", map[string]string{"setup.sh": "exit 1\n"})
	res := g.land(sha, sha, tried)
	if res.Outcome != LandNotRun || res.Pushed || g.remoteMain() != main {
		t.Fatalf("land %+v", res)
	}
	for _, want := range []string{"a commit no try has passed", "git rebase", "intelligence environment try"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("the refusal lacks %q: %s", want, res.Detail)
		}
	}
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	rebased := gitT(t, g.clone, "rev-parse", "HEAD")
	if res := g.land(rebased, "", nil); res.Outcome != LandNotRun {
		t.Fatalf("the rebased commit untried: %+v", res)
	}
	if res := g.land(rebased, "", func(o *LandOptions) { tried(o); o.Signoff, o.Checked = signoffNotNeeded, g.ownPassed(rebased) }); res.Outcome != LandLanded || g.remoteMain() != rebased {
		t.Fatalf("the rebased commit tried: %+v", res)
	}
}

// core.worktree moves where git takes a path from. The environment file is found all the same: an
// untried one is refused, and a try reads the one that is there.
func TestCoreWorktreeHidesNoEnvironment(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	file := "version: 1\ncheck: 'true'\n"
	sha := g.commit(g.clone, "add it", map[string]string{EnvironmentFile: file})
	before := g.remoteMain()
	gitT(t, g.clone, "config", "core.worktree", "../..")
	if res := g.land(sha, "", nil); res.Outcome != LandNotRun || !strings.Contains(res.Detail, "no passing try") || g.remoteMain() != before {
		t.Fatalf("land %+v", res)
	}
	if found, err := findEnvironment(t.Context(), g.env(), g.clone, sha); err != nil || !found.Found || found.Source != file {
		t.Fatalf("found %+v (%v)", found, err)
	}
	if tc, err := writeTryCommit(t.Context(), g.env(), g.clone, "main", sha, "", filepath.Join(t.TempDir(), "out")); err != nil || !tc.Environment.Found {
		t.Fatalf("packed %+v (%v)", tc, err)
	}
}

// The setup a repair run's checks come with runs before them, at a gate and at a land, in a checkout
// apart from theirs. One that fails is a failed required check, and nothing after it runs or lands.
func TestChecksSetUpTheirEnvironmentFirst(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "checks:\n  - {name: made, run: 'test \"$MADE\" = yes && test -s \"$OUT\" && test ! -e built'}\n")
	sha := g.commit(g.clone, "work", map[string]string{"a.txt": "a\n"})
	out := filepath.Join(t.TempDir(), "table")
	env := func(setup string) []string {
		return append(g.env(), EnvCheckEnvironment+`={"env":{"MADE":"yes","OUT":"`+out+`"},"setup":{"run":["`+setup+`"],"timeoutSeconds":30}}`)
	}
	scratch := func() string { return filepath.Join(t.TempDir(), "gate") }
	bad, err := RunGates(t.Context(), env("echo no table; exit 4"), g.clone, sha, scratch())
	if err != nil || bad.Passed() || len(bad.Checks) != 2 || bad.Checks[0].Name != setUpCheck || !strings.Contains(bad.Checks[0].Output, "no table") || bad.Checks[1].Result != GateSkipped {
		t.Fatalf("a failed setup: %+v (%v)", bad, err)
	}
	before := g.remoteMain()
	if res := g.landEnv(sha, "", env("exit 4"), nil); res.Outcome != LandChecksFailed || LandEvidenceProblem(res) != "" || g.remoteMain() != before {
		t.Fatalf("a land whose setup fails: %+v", res)
	}
	good, err := RunGates(t.Context(), env("echo made > $OUT; touch built"), g.clone, sha, scratch())
	if err != nil || !good.Passed() || len(good.Checks) != 1 {
		t.Fatalf("a gate: %+v (%v)", good, err)
	}
	if res := g.landEnv(sha, "", env("touch built"), nil); res.Outcome != LandLanded || len(res.Checks) != 1 {
		t.Fatalf("a land: %+v", res)
	}
	if left := gitT(t, g.clone, "worktree", "list"); strings.Contains(left, "-setup") {
		t.Errorf("left %s", left)
	}
}

func gateAt(t *testing.T, g *landRig, env []string, head string) GateResult {
	t.Helper()
	res, err := RunGates(t.Context(), env, g.clone, head, filepath.Join(t.TempDir(), "gate"))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestLintMakeModes(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "checks:\n  - {name: lint-go, run: make lint-go}\n")
	base := g.remoteMain()
	head := g.commit(g.clone, "require lint", map[string]string{"Makefile": "lint-go:\n\t@false\n"})
	for _, flag := range []string{"MAKEFLAGS=n", "MAKEFLAGS=--just-print", "MFLAGS=-t", "GNUMAKEFLAGS=--ignore-errors", "MAKEFLAGS=i", EnvCheckEnvironment + `={"env":{"MAKEFLAGS":"n"}}`} {
		t.Run(flag, func(t *testing.T) {
			env := withEnv(g.env(), flag)
			gate := gateAt(t, g, env, head)
			if gate.Passed() {
				t.Errorf("lint did not fail: %+v", gate)
			}
			res := g.landEnv(head, "", env, nil)
			if res.Outcome != LandChecksFailed || res.Pushed || g.remoteMain() != base {
				t.Fatalf("land: %+v", res)
			}
		})
	}
}

func TestLandOtherChecks(t *testing.T) {
	t.Parallel()
	const checks = "rebase_recheck: disjoint\nchecks:\n  - {name: eslint, run: 'true', required: true}\n  - {name: suite, run: 'test -f README.md'}\n"
	for _, tc := range []struct {
		name, replacement string
	}{
		{"same tree", ""}, {"optional", ""}, {"disjoint", ""},
		{"renamed", "name: analysis"}, {"timeout", "name: eslint, timeout: 1m"},
		{"settings", "name: eslint, heavy: true"}, {"command", "name: eslint, run: 'exit 0'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gates := checks
			if tc.name == "optional" {
				gates = strings.Replace(gates, "required: true", "required: false", 1)
			}
			p := newPushRig(t, gates)
			head := p.g.commit(p.clone, "change", map[string]string{"notes": "text"})
			if tc.name == "disjoint" {
				p.g.moveMain("other", map[string]string{"other": "other"})
			} else if tc.replacement != "" {
				old := "name: eslint"
				if tc.name == "command" {
					old += ", run: 'true'"
				}
				p.g.moveMain("checks", map[string]string{GatesFile: strings.Replace(gates, old, tc.replacement, 1)})
			}
			q := p.req(head)
			q.Attested = head
			res := p.land(t, q)
			if !res.Pushed || res.Rechecked != (tc.replacement != "") || (tc.replacement == "" && len(res.Checks) != 0) {
				t.Fatalf("land: %+v", res)
			}
		})
	}
}

func TestLandChangedChecksOnDisjointBase(t *testing.T) {
	t.Parallel()
	const disjoint = "rebase_recheck: disjoint\n"
	g := newLandRig(t, disjoint+landGates)
	head := g.commit(g.clone, "add text", map[string]string{"notes": "text\n"})
	if !gateAt(t, g, g.env(), head).Passed() {
		t.Fatal("original checks failed")
	}
	base := g.moveMain("change checks", map[string]string{GatesFile: disjoint + strings.Replace(landGates, "readme, run: test -f README.md", "analysis, run: go vet ./...", 1)})
	res := g.land(head, head, nil)
	if res.Outcome != LandChecksFailed || checkResults(res) != "analysis:fail" || res.Pushed || g.remoteMain() != base {
		t.Fatalf("land: %+v", res)
	}
}
