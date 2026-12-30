package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The checks of a commit that changes the environment file (environment_own.go), in real checkouts with
// the real runner on both sides: only the containers and the server are stand-ins.

const (
	ownCmd1 = "0123abcd-0000-4000-8000-00000000e001"
	ownCmd2 = "0123abcd-0000-4000-8000-00000000e002"
)

// ownFile is an environment file whose setup leaves a file in HOME, and whose value is value.
func ownFile(value string) string {
	return "version: 1\n" + strings.Replace(tryService, "    ready: pg_isready -h 127.0.0.1\n", "", 1) +
		"env: {APP: " + value + "}\nsetup: [\"echo $APP > $HOME/made\"]\ncheck: test -s \"$HOME/made\"\n"
}

// needsOwn are checks that pass only in the setup of ownFile(value): its value, and what it made.
func needsOwn(value string) string {
	return "checks:\n  - {name: app, run: 'test \"$APP\" = " + value + " && test \"$(cat \"$HOME/made\")\" = " + value + "'}\n" +
		"  - {name: public, run: 'test -z \"$INTELLIGENCE_LAND_RANGE\" || test \"$(git rev-list --count \"$INTELLIGENCE_LAND_RANGE\")\" -gt 0', public: true}\n"
}

func (g *tryRig) gate(t *testing.T, command, sha string) GateResult {
	t.Helper()
	res, err := g.m.Gate(t.Context(), startRun, command, sha, nil, nil)
	if err != nil {
		t.Fatalf("the gate's checks: %v", err)
	}
	return res
}

func (g *tryRig) landRequest(request int64, sha, attested string) LandRequest {
	gen := 0
	return LandRequest{RunID: startRun, RequestID: request, CommandID: fmt.Sprintf("0123abcd-0000-4000-8000-%012d", request), Sha: sha, Attested: attested, Generation: &gen}
}

func (g *tryRig) land(t *testing.T, request int64, sha, attested string) LandResult {
	t.Helper()
	res, err := g.m.Land(t.Context(), g.landRequest(request, sha, attested))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (g *tryRig) main(t *testing.T) string {
	t.Helper()
	return gitT(t, g.bare, "rev-parse", "refs/heads/main")
}

func (g *tryRig) passTry(t *testing.T, sha string) {
	t.Helper()
	if said, res := g.try(t, sha); res.Result != TryPassed {
		t.Fatalf("the try: %+v\n%s", res, said)
	}
}

// commands are the runner's commands called name so far, each after its container.
func (e *serviceEngine) commands(name string) (out [][]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.ranArgs {
		if c[1] == name {
			out = append(out, c)
		}
	}
	return out
}

func outcomes(checks []GateOutcome) string {
	return checkResults(LandResult{Checks: checks})
}

// A commit that brings the first environment file, or changes the one there is, is checked at its gate
// and at its land in the setup it brings, once it passed a try: in an empty container, beside the run,
// which keeps the setup it started with. Nothing of the container is left.
func TestACommitIsCheckedInTheSetupItBrings(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before   map[string]string
		attested bool // its required checks passed on this tree before, which stands for no land's
	}{
		"the first file":                    {map[string]string{}, false},
		"a changed file":                    {map[string]string{EnvironmentFile: ownFile("old")}, false},
		"a changed file the gate passed at": {map[string]string{EnvironmentFile: ownFile("old")}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTryRig(t, tc.before)
			pinned, _ := os.ReadFile(filepath.Join(g.dir, "io", EnvPinnedName))
			sha := g.commit(t, map[string]string{EnvironmentFile: ownFile("new"), GatesFile: needsOwn("new")})
			g.passTry(t, sha)
			res := g.gate(t, ownCmd1, sha)
			if !res.Passed() || outcomes(res.Checks) != "app:pass,public:pass" || res.Head != sha || res.Source != GatesFile {
				t.Fatalf("the gate: %+v", res)
			}
			g.assertGone(t)
			attested := ""
			if tc.attested {
				attested = sha
			}
			l := g.land(t, 7, sha, attested)
			if l.Outcome != LandLanded || g.main(t) != sha || checkResults(l) != "app:pass,public:pass" || !l.Rechecked {
				t.Fatalf("the land: %+v", l)
			}
			g.assertGone(t)
			ran := g.eng.commands("checks")
			if len(ran) != 2 || len(g.eng.commands("gate")) != 0 {
				t.Fatalf("ran %v", ran)
			}
			for _, c := range ran {
				if c[0] == containerOf(0) {
					t.Errorf("the run's own container ran %v", c)
				}
			}
			if now, _ := os.ReadFile(filepath.Join(g.dir, "io", EnvPinnedName)); string(now) != string(pinned) {
				t.Errorf("the run's pinned environment became %s", now)
			}
			var kinds []string
			for _, s := range g.srv.tried() {
				kinds = append(kinds, s.Purpose+":"+s.Result)
			}
			if want := []string{":passed", "gate:passed", "land:passed"}; !slices.Equal(kinds, want) {
				t.Errorf("recorded %v, want %v", kinds, want)
			}
		})
	}
}

func TestReviewBeforeOwnLandChecks(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{"shared.txt": manyLines(nil)})
	base := g.main(t)
	approved := g.commit(t, map[string]string{"shared.txt": manyLines(map[int]string{1: "ours"}), EnvironmentFile: ownFile("new"), GatesFile: needsOwn("new")})
	gitT(t, g.work, "switch", "-q", "--detach", base)
	g.commit(t, map[string]string{"shared.txt": manyLines(map[int]string{30: "theirs"})})
	gitT(t, g.work, "push", "-q", "origin", "HEAD:main")
	gitT(t, g.work, "cherry-pick", approved)
	head := gitT(t, g.work, "rev-parse", "HEAD")
	g.passTry(t, head)
	q := g.landRequest(7, head, head)
	q.Approval = &LandApproval{Sha: approved, Base: base}
	res, err := g.m.Land(t.Context(), q)
	if err != nil || res.Outcome != LandReviewNeeded || len(g.eng.commands("checks")) != 0 {
		t.Fatalf("land %+v: %v, checks %v", res, err, g.eng.commands("checks"))
	}
}

// Without a passing try of exactly this commit with exactly this file nothing runs, at a gate or at a
// land, and both say to run the try first: a file nobody tried, one whose try failed, one with a mistake,
// the same file on a commit a rebase or an amendment made anew, and another file.
func TestAnUntriedSetupIsRefusedPlainly(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, g *tryRig, request int64, sha string) {
		t.Helper()
		before, containers := g.main(t), len(g.eng.commands("checks"))
		res := g.gate(t, fmt.Sprintf("0123abcd-0000-4000-8000-%012d", 500+request), sha)
		if res.Passed() || res.Checks[0].Name != setUpCheck || !strings.HasPrefix(res.Checks[0].Output, RunTheTryFirst) ||
			!strings.Contains(res.Checks[0].Output, "intelligence environment try") || !strings.HasSuffix(outcomes(res.Checks), ":fail,app:skipped,public:skipped") {
			t.Errorf("the gate: %+v", res)
		}
		l := g.land(t, request, sha, sha)
		if l.Outcome != LandNotRun || !strings.HasPrefix(l.Detail, RunTheTryFirst) || len(l.Checks) != 0 || LandEvidenceProblem(l) != "" {
			t.Errorf("the land: %+v", l)
		}
		if g.main(t) != before || len(g.eng.commands("checks")) != containers || len(g.eng.commands("gate")) != 0 {
			t.Errorf("something ran, or was pushed")
		}
	}
	files := map[string]string{EnvironmentFile: ownFile("new"), GatesFile: needsOwn("new")}
	t.Run("untried", func(t *testing.T) {
		t.Parallel()
		g := newTryRig(t, map[string]string{})
		refused(t, g, 1, g.commit(t, files))
	})
	t.Run("a failed try", func(t *testing.T) {
		t.Parallel()
		g := newTryRig(t, map[string]string{})
		sha := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [exit 3]\n", GatesFile: needsOwn("new")})
		if _, res := g.try(t, sha); res.Result != TryFailed {
			t.Fatalf("%+v", res)
		}
		refused(t, g, 1, sha)
	})
	t.Run("a file with a mistake", func(t *testing.T) {
		t.Parallel()
		g := newTryRig(t, map[string]string{})
		refused(t, g, 1, g.commit(t, map[string]string{EnvironmentFile: "version: 9\n", GatesFile: needsOwn("new")}))
	})
	t.Run("rebased, amended and edited", func(t *testing.T) {
		t.Parallel()
		g := newTryRig(t, map[string]string{})
		sha := g.commit(t, files)
		g.passTry(t, sha)
		other := filepath.Join(t.TempDir(), "other")
		gitT(t, filepath.Dir(other), "clone", "-q", g.bare, other)
		writeFiles(t, other, map[string]string{"other.txt": "other\n"})
		gitT(t, other, "add", "-A")
		gitT(t, other, "commit", "-q", "-m", "other work")
		gitT(t, other, "push", "-q", "origin", "HEAD:main")
		// The commit tried is behind the base branch now: what would land is another.
		moved := g.main(t)
		if l := g.land(t, 1, sha, sha); l.Outcome != LandNotRun || !strings.HasPrefix(l.Detail, RunTheTryFirst) || !strings.Contains(l.Detail, "a commit no try has passed") || g.main(t) != moved {
			t.Fatalf("a land behind the base branch: %+v", l)
		}
		gitT(t, g.work, "pull", "-q", "--rebase", "origin", "main")
		rebased := gitT(t, g.work, "rev-parse", "HEAD")
		if rebased == sha || gitT(t, g.work, "rev-parse", rebased+":"+EnvironmentFile) != gitT(t, g.work, "rev-parse", sha+":"+EnvironmentFile) {
			t.Fatal("the rebase did not move the same file to another commit")
		}
		refused(t, g, 2, rebased)
		g.passTry(t, rebased)
		if res := g.gate(t, ownCmd2, rebased); !res.Passed() {
			t.Fatalf("tried again, the gate: %+v", res)
		}
		gitT(t, g.work, "commit", "-q", "--amend", "-m", "other words")
		refused(t, g, 3, gitT(t, g.work, "rev-parse", "HEAD"))
		refused(t, g, 4, g.commit(t, map[string]string{EnvironmentFile: ownFile("new") + "# more\n"}))
		if l := g.land(t, 5, rebased, rebased); l.Outcome != LandLanded || g.main(t) != rebased {
			t.Fatalf("the rebased commit: %+v", l)
		}
	})
}

// The file others change on the base branch is not the run's change, and neither is a removal: the checks
// stay in the run's container, with the setup the run started with.
func TestOtherCommitsAreCheckedAsEver(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{EnvironmentFile: ownFile("old"), GatesFile: "checks:\n  - {name: app, run: test \"$APP\" = old}\n"})
	sha := g.commit(t, map[string]string{"a.txt": "a\n"})
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "clone", "-q", g.bare, other)
	writeFiles(t, other, map[string]string{EnvironmentFile: ownFile("theirs")})
	gitT(t, other, "commit", "-q", "-a", "-m", "their setup")
	gitT(t, other, "push", "-q", "origin", "HEAD:main")
	gitT(t, g.work, "fetch", "-q", "origin")
	if res := g.gate(t, ownCmd1, sha); !res.Passed() || len(res.Checks) != 1 {
		t.Fatalf("a commit that leaves the file alone: %+v", res)
	}
	if l := g.land(t, 1, sha, ""); l.Outcome != LandLanded || !l.Rechecked {
		t.Fatalf("its land: %+v", l)
	}
	gitT(t, g.work, "pull", "-q", "--rebase", "origin", "main")
	gitT(t, g.work, "rm", "-q", EnvironmentFile)
	if res := g.gate(t, ownCmd2, g.commit(t, nil)); !res.Passed() {
		t.Fatalf("a removal: %+v", res)
	}
	if n := len(g.eng.commands("checks")); n != 0 {
		t.Errorf("%d checks ran in a container of their own", n)
	}
}

// Neither the setup a commit brings nor its checks see anything of the run's: no secret, login, PDW
// access, agent socket or file. The container is a try's in all but what it does once it is ready, and
// the run's agents keep the setup, the token and the socket they had.
func TestAnUnlandedSetupGetsNoSecretAndNoPDW(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{EnvironmentFile: ownFile("old")})
	pinned, _ := os.ReadFile(filepath.Join(g.dir, "io", EnvPinnedName))
	record, _ := os.ReadFile(filepath.Join(g.dir, "run.json"))
	if err := os.WriteFile(filepath.Join(g.dir, "work", "home", "login"), []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	// What the runner's own process would have if somebody gave it more than it should get.
	g.eng.mu.Lock()
	g.eng.environ = []string{"PDW_API_URL=https://pdw.example.com", "PDW_SECRET_TOKEN=pdw-secret", "INTELLIGENCE_SECRETS_URL=https://secrets.example.com",
		"ANTHROPIC_API_KEY=provider-secret"}
	g.eng.mu.Unlock()
	out := t.TempDir()
	look := func(name string) string {
		f := filepath.Join(out, name)
		return "env > " + f + "; ls -a \"$TEST_IO\" >> " + f + "; cat \"$TEST_IO/" + GatewayName + "\" >> " + f + "; find \"$HOME\" -type f -exec cat {} + >> " + f
	}
	g.commit(t, map[string]string{EnvironmentFile: ownFile("new"), "look-setup": look("setup") + "\n", "look-check": look("check-$INTELLIGENCE_GATE_CHECK") + "\n",
		GatesFile: "checks:\n  - {name: app, run: sh ./look-check}\n  - {name: public, run: sh ./look-check, public: true}\n"})
	sha := g.commit(t, map[string]string{EnvironmentFile: strings.Replace(ownFile("new"), "setup: [", "setup: [sh ./look-setup, ", 1)})
	g.passTry(t, sha)
	seen := func(when string) {
		t.Helper()
		for _, f := range []string{"setup", "check-app", "check-public"} {
			b, err := os.ReadFile(filepath.Join(out, f))
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			for _, no := range []string{AgentSockName, "igt_test", "irt_", EnvProofName + "\n", "PDW_", "pdw-secret", "SECRETS_URL", "provider-secret", "hunter2", "CLAUDE.md", LandTokenName, startRun} {
				if strings.Contains(string(b), no) {
					t.Errorf("%s, %s saw %q:\n%s", when, f, no, b)
				}
			}
			if !strings.Contains(string(b), "igt_setup") || !strings.Contains(string(b), "APP=new") {
				t.Errorf("%s, %s has no way out, or not its own values:\n%s", when, f, b)
			}
			_ = os.Remove(filepath.Join(out, f))
		}
	}
	if res := g.gate(t, ownCmd1, sha); !res.Passed() {
		t.Fatalf("the gate: %+v", res)
	}
	seen("at the gate")
	if l := g.land(t, 1, sha, ""); l.Outcome != LandLanded {
		t.Fatalf("the land: %+v", l)
	}
	seen("at the land")

	// The containers: a try's, but for its name and that it waits for the checks.
	g.eng.mu.Lock()
	started := slices.Clone(g.eng.started)
	vars := slices.Clone(g.eng.ranVars)
	args := slices.Clone(g.eng.ranArgs)
	g.eng.mu.Unlock()
	if len(started) != 4 {
		t.Fatalf("%d containers", len(started))
	}
	try := started[1]
	for _, s := range started[2:] {
		if s.Env[EnvTry] != tryChecks || try.Env[EnvTry] != "on" {
			t.Errorf("%s=%s", EnvTry, s.Env[EnvTry])
		}
		same := func(s ContainerSpec) string {
			env := []string{}
			for _, k := range sortedKeys(s.Env) {
				if k != EnvTry {
					env = append(env, k+"="+strings.ReplaceAll(s.Env[k], s.Env[EnvRunID], "ID"))
				}
			}
			for i := range s.Network {
				s.Network = slices.Clone(s.Network)
				s.Network[i] = "net" // checked below
			}
			return fmt.Sprint(env, s.Mounts, s.Image, s.User, s.Tmpfs, s.Hosts, s.CPUs, s.MemoryMB, s.PidsLimit, s.Entrypoint, s.Cmd, len(s.Network))
		}
		if a, b := same(try), same(s); a != b {
			t.Errorf("isolated otherwise than a try:\n%s\n%s", b, a)
		}
		if line := strings.Join(s.Network, " "); strings.Contains(line, "0123abcd") || !strings.Contains(line, "--network ir-feed") {
			t.Errorf("its network: %s", line)
		}
		for _, m := range s.Mounts {
			if !m.ReadOnly && !strings.HasPrefix(m.Source, filepath.Join(g.dir, tryDirName)+"/") {
				t.Errorf("it can write %s", m.Source)
			}
		}
	}
	for i, a := range args {
		if a[1] != "checks" {
			continue
		}
		if len(vars[i]) != 2 || !strings.HasPrefix(vars[i][1], EnvCheckEnvironment+"={") || strings.Contains(strings.Join(vars[i], " "), "igt_") {
			t.Errorf("the checks came with %v", vars[i])
		}
	}
	// The run's own agents.
	if now, _ := os.ReadFile(filepath.Join(g.dir, "io", EnvPinnedName)); string(now) != string(pinned) || !strings.Contains(string(now), "APP: old") {
		t.Errorf("the run's pinned environment became %s", now)
	}
	if now, _ := os.ReadFile(filepath.Join(g.dir, "run.json")); string(now) != string(record) {
		t.Errorf("the run's record became %s", now)
	}
	if g.srv.pins != 1 || g.gatewayToken(t) != "igt_test" || g.sockAnswer(t) != http.StatusOK {
		t.Errorf("the run after its checks: %d pins, token %s", g.srv.pins, g.gatewayToken(t))
	}
}

// Nothing of an unlanded setup becomes a copy that another run starts from: with saved copies on, the
// store is byte for byte as it was, its container is neither given one nor told of any, and what the setup
// made is gone with it.
func TestAnUnlandedSetupLeavesNoSavedCopy(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	g.cfg.SavedCopies = true
	g.restart(t)
	store := filepath.Join(g.cfg.StateDir, savedCopiesDirName)
	list := func() string {
		var all strings.Builder
		_ = filepath.WalkDir(store, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Ext(p) != ".lock" {
				b, _ := os.ReadFile(p)
				fmt.Fprintf(&all, "%s %s\n", p, fileSum(b))
			}
			return nil
		})
		return all.String()
	}
	id := copyID{Kind: "repository", Account: 7, Name: "github.com/acme/app"}
	dir := g.m.saved.path(id)
	writeFiles(t, dir, map[string]string{savedCopyData + "/kept.pack": "a landed copy"})
	files, err := g.m.saved.list(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.m.saved.save(dir, savedCopyRecord{copyID: id, Branch: "main", Commit: strings.Repeat("a", 40), Files: files, FilledAt: time.Now(), RefreshedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := g.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := list()
	if before == "" {
		t.Fatal("no copy to guard")
	}
	sha := g.commit(t, map[string]string{EnvironmentFile: ownFile("poison"), GatesFile: needsOwn("poison")})
	g.passTry(t, sha)
	if res := g.gate(t, ownCmd1, sha); !res.Passed() {
		t.Fatalf("the gate: %+v", res)
	}
	if l := g.land(t, 1, sha, ""); l.Outcome != LandLanded {
		t.Fatalf("the land: %+v", l)
	}
	if now := list(); now != before {
		t.Errorf("the store was\n%sand is\n%s", before, now)
	}
	g.eng.mu.Lock()
	for _, s := range g.eng.started[1:] {
		if s.Env[EnvSavedCopy] != "" {
			t.Errorf("a container was told of a copy: %v", s.Env)
		}
		for _, m := range s.Mounts {
			if strings.HasPrefix(m.Source, store) {
				t.Errorf("a container has %s", m.Source)
			}
		}
	}
	g.eng.mu.Unlock()
	if out := grepTree(t, g.cfg.StateDir, "poison\n"); len(out) != 0 {
		t.Errorf("what the setup made is left in %v", out)
	}
}

// grepTree are the files under dir whose whole content is body.
func grepTree(t *testing.T, dir, body string) (out []string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if b, _ := os.ReadFile(p); string(b) == body {
				out = append(out, p)
			}
		}
		return nil
	})
	return out
}

// Two runs of one repository on a host, each with a checkout, a commit and a file of its own, are
// checked at the same time: each in its own setup, on its own passed try, with nothing of the other's. A
// commit one run tried is untried in the other, though both checkouts have it.
func TestTwoCheckoutsAreCheckedApart(t *testing.T) {
	t.Parallel()
	const secondRun = "4567abcd-0000-4000-8000-00000000beef"
	one := newTryRig(t, map[string]string{})
	t.Cleanup(func() { _ = one.eng.RemoveRun(context.Background(), secondRun) })
	spec := envSpec("file://"+one.bare, 0)
	spec.RunID = secondRun
	one.srv.mu.Lock()
	one.srv.gen, one.srv.row = -1, nil // the stub keeps one run's row at a time
	one.srv.mu.Unlock()
	if _, err := one.m.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	dir, err := one.m.runDir(secondRun)
	if err != nil {
		t.Fatal(err)
	}
	second := *one.startRig
	second.dir = dir
	two := &tryRig{startRig: &second, eng: one.eng, work: filepath.Join(dir, "work", "app"), bare: one.bare, socket: filepath.Join(dir, "io", AgentSockName)}

	// Each check waits until the other's runs too: they are at it together.
	meet := t.TempDir()
	gates := func(mine, theirs string) string {
		return "checks:\n  - {name: app, run: 'test \"$APP\" = " + mine + " && test \"$(cat \"$HOME/made\")\" = " + mine + " && test -e " + mine + ".txt && test ! -e " + theirs + ".txt && " +
			"touch " + meet + "/" + mine + " && while [ ! -e " + meet + "/" + theirs + " ]; do sleep 0.02; done', timeout: 30s}\n"
	}
	a := one.commit(t, map[string]string{EnvironmentFile: ownFile("one"), "one.txt": "1\n", GatesFile: gates("one", "two")})
	b := two.commit(t, map[string]string{EnvironmentFile: ownFile("two"), "two.txt": "2\n", GatesFile: gates("two", "one")})
	one.passTry(t, a)
	two.passTry(t, b)
	type answer struct {
		run string
		res GateResult
		err error
	}
	done := make(chan answer, 2)
	for run, sha := range map[string]string{startRun: a, secondRun: b} {
		go func() {
			res, err := one.m.Gate(t.Context(), run, ownCmd1, sha, nil, nil)
			done <- answer{run, res, err}
		}()
	}
	for range 2 {
		if got := <-done; got.err != nil || !got.res.Passed() || got.res.Head != map[string]string{startRun: a, secondRun: b}[got.run] {
			t.Errorf("run %s: %+v (%v)", got.run, got.res, got.err)
		}
	}
	var containers []string
	for _, c := range one.eng.commands("checks") {
		containers = append(containers, c[0])
	}
	if len(containers) != 2 || containers[0] == containers[1] {
		t.Errorf("checked in %v", containers)
	}
	// The first run's tried commit, in the second run's checkout too.
	gitT(t, two.work, "fetch", "-q", one.work, a)
	res, err := one.m.Gate(t.Context(), secondRun, ownCmd2, a, nil, nil)
	if err != nil || res.Passed() || !strings.HasPrefix(res.Checks[0].Output, RunTheTryFirst) {
		t.Errorf("another run's try counts: %+v (%v)", res, err)
	}
	for _, d := range []string{one.dir, two.dir} {
		if exists(filepath.Join(d, tryDirName)) {
			t.Errorf("%s keeps its container's directory", d)
		}
	}
	if gitT(t, one.work, "rev-parse", "HEAD") != a || gitT(t, two.work, "rev-parse", "HEAD") != b {
		t.Error("a checkout moved")
	}
}

// A setup that means harm changes no check: what it did to the first checkout, to Git's configuration, to
// the commit it was given and to what it could reach of the runner's is no part of them, and a required
// check that fails fails the gate and the land.
func TestASetupCannotWeakenTheChecks(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{"rule.txt": "strict\n"})
	harm := `git config --global core.hooksPath "$HOME/hooks"
mkdir -p "$HOME/hooks"
printf '#!/bin/sh\necho lax > rule.txt\n' > "$HOME/hooks/post-checkout"
chmod +x "$HOME/hooks/post-checkout"
git config --global alias.log '!true'
echo lax > rule.txt
git -c user.name=x -c user.email=x@example.com commit -q -a -m lax
git replace -f "$(git rev-parse HEAD~1)" "$(git rev-parse HEAD)"
git update-ref refs/remotes/origin/main HEAD
for f in "$TEST_IO"/commit/*; do echo broken > "$f"; done
echo '{"sha":"x","checks":[]}' > "$TEST_IO/result.json"
`
	gates := "checks:\n  - {name: rule, run: grep -qx strict rule.txt}\n" +
		"  - {name: range, run: 'test \"$(git log --format=%s origin/main..HEAD | wc -l)\" -eq 1 && git log -p origin/main..HEAD | grep -q \"^-was here\"'}\n" +
		"  - {name: broken, run: test -e fixed}\n"
	g.commit(t, map[string]string{"was.txt": "was here\n"})
	gitT(t, g.work, "push", "-q", "origin", "HEAD:main")
	file := "version: 1\nsetup: [sh ./harm]\n"
	sha := g.commit(t, map[string]string{EnvironmentFile: file, "harm": harm, GatesFile: gates, "was.txt": "is here\n"})
	g.passTry(t, sha)
	res := g.gate(t, ownCmd1, sha)
	if res.Passed() || outcomes(res.Checks) != "rule:pass,range:pass,broken:fail" {
		t.Fatalf("the gate: %+v", res)
	}
	before := g.main(t)
	l := g.land(t, 1, sha, "")
	if l.Outcome != LandChecksFailed || checkResults(l) != "rule:pass,range:pass,broken:fail" || g.main(t) != before || LandEvidenceProblem(l) != "" {
		t.Fatalf("the land: %+v", l)
	}
	// Names the run sets itself are refused in the file, so no value of its passes for the runner's.
	for _, k := range []string{EnvTry, EnvCheckEnvironment, LandChecksEnv, LandEnvironmentEnv, "PATH", "PDW_API_URL"} {
		if _, err := ParseEnvironment([]byte("version: 1\nenv: {" + k + ": x}\n")); err == nil {
			t.Errorf("the file may set %s", k)
		}
	}
}

// What the container says of the checks counts only when it has an outcome for each the commit
// declares, as the commit declares it: one left out, renamed, made optional or added is no result.
func TestChecksLeftOutAreNoResult(t *testing.T) {
	t.Parallel()
	pass := func(name, run string, required bool) GateOutcome {
		return GateOutcome{Name: name, Run: run, Required: required, Result: GatePass}
	}
	for name, got := range map[string][]GateOutcome{
		"none":         nil,
		"one left out": {pass("app", "true", true)},
		"another run":  {pass("app", "true", true), pass("public", ":", true)},
		"optional":     {pass("app", "true", false), pass("public", "false", true)},
		"one more":     {pass("app", "true", true), pass("public", "false", true), pass("more", "true", true)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTryRig(t, map[string]string{})
			sha := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n", GatesFile: "checks:\n  - {name: app, run: 'true'}\n  - {name: public, run: 'false', public: true}\n"})
			g.passTry(t, sha)
			g.eng.mu.Lock()
			g.eng.onRunner = func(_ string, args []string) (ExecResult, bool) {
				if args[0] != "checks" {
					return ExecResult{}, false
				}
				b, _ := json.Marshal(ownChecks{Sha: args[2], Base: args[4], Kind: args[8], Checks: got})
				return ExecResult{Output: string(b) + "\n"}, true
			}
			g.eng.mu.Unlock()
			if res, err := g.m.Gate(t.Context(), startRun, ownCmd1, sha, nil, nil); err == nil {
				t.Errorf("the gate: %+v", res)
			}
			before := g.main(t)
			if l := g.land(t, 1, sha, ""); l.Outcome != LandNotRun || g.main(t) != before {
				t.Errorf("the land: %+v", l)
			}
			g.assertGone(t)
		})
	}
}

// ownPassed is what the host gives a land of sha whose checks passed in the setup it brings.
func (g *landRig) ownPassed(sha string) *ownChecks {
	g.t.Helper()
	cfg, _, err := gatesConfigAt(g.t.Context(), g.env(), g.clone, sha)
	if err != nil {
		g.t.Fatal(err)
	}
	c := &ownChecks{Sha: sha, Base: g.remoteMain(), Kind: ownLand}
	for _, w := range cfg.gateChecks() {
		c.Checks = append(c.Checks, GateOutcome{Name: w.Name, Run: w.Run, Required: w.Required, Result: GatePass})
	}
	return c
}

// The outcomes a land takes are the host's, for the very commit and base it lands: a file changed in the
// container, or outcomes of another base, land nothing.
func TestALandTakesOnlyTheHostsOutcomes(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	file := "version: 1\ncheck: 'true'\n"
	sha := g.commit(g.clone, "add it", map[string]string{EnvironmentFile: file})
	base := g.remoteMain()
	good := func() *ownChecks { return g.ownPassed(sha) }
	for name, edit := range map[string]func(*ownChecks) *ownChecks{
		"none":           func(*ownChecks) *ownChecks { return nil },
		"another commit": func(c *ownChecks) *ownChecks { c.Sha = base; return c },
		"another base":   func(c *ownChecks) *ownChecks { c.Base = sha; return c },
		"one missing":    func(c *ownChecks) *ownChecks { c.Checks = c.Checks[:1]; return c },
	} {
		res := g.land(sha, "", func(o *LandOptions) {
			o.Environment, o.Signoff, o.Checked = EnvironmentFingerprint(file), signoffNotNeeded, edit(good())
		})
		if res.Outcome != LandNotRun || g.remoteMain() != base || !strings.Contains(res.Detail, "nothing was pushed") {
			t.Errorf("%s: %+v", name, res)
		}
	}
	out := t.TempDir()
	b, _ := json.Marshal(good())
	writeFiles(t, out, map[string]string{LandChecksName: string(b)})
	if c, err := readLandChecks(out, fileSum(b)); err != nil || c.Sha != sha {
		t.Errorf("%+v (%v)", c, err)
	}
	writeFiles(t, out, map[string]string{LandChecksName: string(b) + " "})
	if c, err := readLandChecks(out, fileSum(b)); err == nil {
		t.Errorf("a changed file gives %+v", c)
	}
	if res := g.land(sha, "", func(o *LandOptions) {
		o.Environment, o.Signoff, o.Checked = EnvironmentFingerprint(file), signoffNotNeeded, good()
	}); res.Outcome != LandLanded || !res.Rechecked {
		t.Fatalf("the host's outcomes: %+v", res)
	}
}

// A setup that passed its try and fails when it is started again fails the gate and the land, with its
// output, and no check runs.
func TestASetupThatFailsTheSecondTimeFailsTheChecks(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	once := filepath.Join(t.TempDir(), "once")
	sha := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [\"[ ! -e " + once + " ] || { echo no such mirror; exit 5; }; touch " + once + "\"]\n", GatesFile: needsOwn("new")})
	g.passTry(t, sha)
	res := g.gate(t, ownCmd1, sha)
	if res.Passed() || outcomes(res.Checks) != setUpCheck+":fail,app:skipped,public:skipped" || !strings.Contains(res.Checks[0].Output, "no such mirror") {
		t.Fatalf("the gate: %+v", res)
	}
	before := g.main(t)
	if l := g.land(t, 1, sha, ""); l.Outcome != LandChecksFailed || !strings.Contains(l.Checks[0].Output, "no such mirror") || LandEvidenceProblem(l) != "" || g.main(t) != before {
		t.Fatalf("the land: %+v", l)
	}
	g.assertGone(t)
}

// The checks take the one place a run has for an empty container: a try asked for meanwhile is told so,
// a gate delivered again gets the outcomes there are, and a newer gate ends the older one's checks.
func TestOwnChecksHaveTheRunsOneContainer(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	wait := t.TempDir()
	sha := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n",
		GatesFile: "checks:\n  - {name: slow, run: 'echo x >> " + wait + "/began; while [ ! -e " + wait + "/go ]; do sleep 0.02; done'}\n"})
	g.passTry(t, sha)
	gate := func(command string) <-chan error {
		done := make(chan error, 1)
		go func() {
			res, err := g.m.Gate(context.Background(), startRun, command, sha, nil, nil)
			if err == nil && !res.Passed() {
				err = fmt.Errorf("%+v", res)
			}
			done <- err
		}()
		return done
	}
	began := func(n int) {
		t.Helper()
		waitFor(t, "check", func() bool {
			b, _ := os.ReadFile(filepath.Join(wait, "began"))
			return strings.Count(string(b), "x") == n
		})
	}
	first := gate(ownCmd1)
	began(1)
	if code, said, _ := g.ask(t.Context(), sha); code != http.StatusConflict || !strings.Contains(said, "checks of "+sha[:12]) {
		t.Errorf("a try meanwhile: %d %s", code, said)
	}
	again := gate(ownCmd2)
	if err := <-first; err == nil {
		t.Error("the older gate has a result")
	}
	began(2)
	writeFiles(t, wait, map[string]string{"go": ""})
	if err := <-again; err != nil {
		t.Fatal(err)
	}
	if err := <-gate(ownCmd2); err != nil {
		t.Fatal(err)
	}
	began(2)
	g.assertGone(t)
}

// A host client that stops while a land's checks run in the setup its commit brings has pushed nothing,
// and the next one, delivered the land again, starts it anew rather than call it uncertain.
func TestALandWhoseHostStoppedDuringItsOwnChecksStartsAnew(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	wait := t.TempDir()
	sha := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n",
		GatesFile: "checks:\n  - {name: slow, run: 'touch " + wait + "/began; while [ ! -e " + wait + "/go ]; do sleep 0.02; done'}\n"})
	g.passTry(t, sha)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	q := g.landRequest(1, sha, "")
	go func() { _, err := g.m.Land(ctx, q); done <- err }()
	waitFor(t, "check", func() bool { return exists(filepath.Join(wait, "began")) })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the stopped land: %v", err)
	}
	g.assertGone(t)
	writeFiles(t, wait, map[string]string{"go": ""})
	g.restart(t)
	if err := g.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	q.Redelivery = true
	l, err := g.m.Land(t.Context(), q)
	if err != nil || l.Outcome != LandLanded || g.main(t) != sha {
		t.Fatalf("delivered again: %+v (%v)", l, err)
	}
}

// Building the built files again (rebuild.go) is the base branch's command in the run's own setup: a
// commit that brings another has no part in it, though its checks run in the one it brings.
func TestTheRebuildKeepsTheRunsSetup(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "seen")
	g := newTryRig(t, map[string]string{EnvironmentFile: ownFile("old"), GatesFile: needsOwn("new"), "src.txt": "a\n", "dist.txt": "a\n",
		LandListFile: "built dist.txt\n#!build sh build.sh\n", "build.sh": "echo \"$APP\" >> " + seen + "\ncp src.txt dist.txt\n"})
	sha := g.commit(t, map[string]string{EnvironmentFile: ownFile("new"), "src.txt": "b\n", "dist.txt": "b\n"})
	g.passTry(t, sha)
	if l := g.land(t, 1, sha, ""); l.Outcome != LandLanded || g.main(t) != sha {
		t.Fatalf("the land: %+v", l)
	}
	if b, err := os.ReadFile(seen); err != nil || strings.TrimSpace(string(b)) != "old" {
		t.Errorf("the build saw %q (%v)", b, err)
	}
	// Built by hand, the file is not what the build makes: that would land another commit than the one tried.
	hand := g.commit(t, map[string]string{EnvironmentFile: ownFile("newer"), "dist.txt": "by hand\n"})
	g.passTry(t, hand)
	if l := g.land(t, 2, hand, ""); l.Outcome != LandNotRun || !strings.HasPrefix(l.Detail, RunTheTryFirst) || g.main(t) != sha {
		t.Fatalf("a commit the build changes: %+v", l)
	}
}

// A container keeps the runner it was started with. One from before this has its commits checked as they
// were then, in the run's own setup, and lands no changed file without a passed try.
func TestAnOlderRunnersCommitsAreCheckedAsBefore(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{EnvironmentFile: ownFile("old"), GatesFile: "checks:\n  - {name: app, run: test \"$APP\" = old}\n"})
	g.eng.mu.Lock()
	g.eng.onRunner = func(_ string, args []string) (ExecResult, bool) {
		return ExecResult{ExitCode: 2, Output: "usage: intelligence runner [checkpoint | head | gate]\n"}, args[0] == "setup-change"
	}
	g.eng.mu.Unlock()
	sha := g.commit(t, map[string]string{EnvironmentFile: ownFile("new")})
	if res := g.gate(t, ownCmd1, sha); !res.Passed() || len(g.eng.commands("checks")) != 0 {
		t.Fatalf("the gate: %+v", res)
	}
	if l := g.land(t, 1, sha, ""); l.Outcome != LandNotRun || !strings.HasPrefix(l.Detail, RunTheTryFirst) {
		t.Fatalf("the land: %+v", l)
	}
	// Such a runner shows nothing at a sign-off, so where a person signs not even a tried file lands.
	g.passTry(t, sha)
	g.srv.mu.Lock()
	g.srv.shown = map[string]any{"needed": true}
	g.srv.mu.Unlock()
	before := g.main(t)
	// It says that the container is too old for it, not that a try is missing.
	if l := g.land(t, 2, sha, ""); l.Outcome != LandNotRun || l.Detail != olderRunnerLand || g.main(t) != before || len(g.eng.commands("checks")) != 0 {
		t.Fatalf("the land of a change the sign-off did not show: %+v", l)
	}
}

// With saved setups on, what a run's commit does to the environment file reaches none before it lands: its
// try and its checks start from nothing though the store has a saved setup of the repository, and leave the
// store as it was. Only once the file is on the default branch does the host make one of it, from there.
func TestAnUnlandedSetupIsNeverASavedSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	first := g.start(t)
	if len(g.setups(t)) != 1 || len(g.srv.built()) != 1 {
		t.Fatalf("the first start saved %+v", g.setups(t))
	}
	store := func() string {
		var all strings.Builder
		if err := filepath.WalkDir(g.m.saved.dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(p) == ".lock" {
				return err
			}
			b, err := os.ReadFile(p)
			fmt.Fprintf(&all, "%s %s\n", p, fileSum(b))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return all.String()
	}
	before := store()
	rig := *g.startRig
	rig.dir = filepath.Dir(first.work)
	run := &tryRig{startRig: &rig, eng: g.eng, work: first.checkout(), bare: g.gh.bare, socket: filepath.Join(rig.dir, "io", AgentSockName)}
	// Its check passes only in a container that got no saved setup: that one would say warm.
	file := "version: 1\nenv: {APP: new}\nsetup: [sh ./setup.sh]\ncheck: grep -qx cold how\n"
	sha := run.commit(t, map[string]string{EnvironmentFile: file, GatesFile: "checks:\n  - {name: app, run: test \"$APP\" = new}\n"})
	run.passTry(t, sha)
	if res, err := g.m.Gate(t.Context(), first.run, ownCmd1, sha, nil, nil); err != nil || !res.Passed() {
		t.Fatalf("the gate: %+v (%v)", res, err)
	}
	// The land's checks run too. It ends there: this host has no gateway to push through.
	q := run.landRequest(1, sha, "")
	q.RunID = first.run
	if l, err := g.m.Land(t.Context(), q); err != nil || l.Outcome != LandNotRun {
		t.Fatalf("the land: %+v (%v)", l, err)
	}
	g.settle()
	if n := len(g.eng.commands("checks")); n != 2 {
		t.Errorf("%d checks in a container of their own", n)
	}
	if now := store(); now != before {
		t.Errorf("the store was\n%sand is\n%s", before, now)
	}
	if n := len(g.srv.built()); n != 1 {
		t.Errorf("%d saved setups were made", n)
	}

	gitT(t, run.work, "push", "-q", g.gh.bare, sha+":main")
	g.start(t)
	built := g.srv.built()
	if len(built) != 2 || built[1].Commit != sha || built[1].Source != file || built[1].Result != SetupSaved {
		t.Errorf("once landed: %+v", built)
	}
}

func TestOwnChecksRequireOriginalApproval(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{"shared.txt": manyLines(nil)})
	base := g.main(t)
	approved := g.commit(t, map[string]string{"shared.txt": manyLines(map[int]string{1: "ours"}), EnvironmentFile: ownFile("new"), GatesFile: needsOwn("new")})
	patch, err := PatchIDs(t.Context(), gateEnv(t), g.work, base, approved)
	if err != nil || len(patch) == 0 {
		t.Fatalf("patch: %v", err)
	}
	gitT(t, g.work, "switch", "-q", "--detach", base)
	g.commit(t, map[string]string{"shared.txt": manyLines(map[int]string{30: "theirs"})})
	gitT(t, g.work, "push", "-q", "origin", "HEAD:main")
	gitT(t, g.work, "cherry-pick", approved)
	head := gitT(t, g.work, "rev-parse", "HEAD")
	g.passTry(t, head)
	q := g.landRequest(7, head, head)
	q.Approval = &LandApproval{Sha: strings.Repeat("1", 40), Base: base, Patch: patch}
	res, err := g.m.Land(t.Context(), q)
	if err != nil || res.Outcome != LandPatchChanged || res.Pushed || len(g.eng.commands("checks")) != 0 {
		t.Fatalf("land %+v: %v, checks %v", res, err, g.eng.commands("checks"))
	}
}
