package runner

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const buildToken = "igt_the-making-of-one-saved-setup-0123456789"

// setupRig is a copyRig that keeps setups too. Its repository's setup is setup.sh, and hold is a file that keeps
// the making of a copy in its setup while it is there.
type setupRig struct {
	*copyRig
	hold string
}

const setupYAML = "version: 1\nsetup: [sh ./setup.sh]\ncheck: test -s made && sh ./check.sh\n"

// cacheSetup says in how whether it found its cache, and makes it if it did not.
const cacheSetup = `if [ -e "$HOME/.cache/tool" ]; then echo warm > how; else echo cold > how; mkdir -p "$HOME/.cache"; echo built > "$HOME/.cache/tool"; fi
mkdir -p deps/bin && echo dep > deps/dep && ln -sf ../dep deps/bin/dep && echo x > made
`

func newSetupRig(t *testing.T, files map[string]string) *setupRig {
	t.Helper()
	g := &setupRig{copyRig: newCopyRig(t), hold: filepath.Join(t.TempDir(), "hold")}
	all := map[string]string{EnvironmentFile: setupYAML, "setup.sh": cacheSetup, "check.sh": "echo checked > checked\n", "uv.lock": "one\n",
		".gitignore": "checked\ndeps/\nhow\nmade\nbig\nkept\nhalf-done\nro/\n"}
	maps.Copy(all, files)
	all["setup.sh"] = "if [ \"$(git rev-parse --abbrev-ref HEAD)\" = " + setupBuildBranch + " ]; then while [ -e " + g.hold + " ]; do sleep 0.02; done; fi\n" + all["setup.sh"]
	writeFiles(t, g.gh.src, all)
	g.gh.push(t, "an environment")
	g.cfg.SavedSetups, g.cfg.BuildPoll = true, 10*time.Millisecond
	g.restart(t)
	return g
}

// setupDetails are what run's services and setup phases said.
func (g *setupRig) setupDetails(run string) (out []string) {
	g.srv.mu.Lock()
	defer g.srv.mu.Unlock()
	name, _ := ContainerName(run, 0)
	for _, r := range g.srv.reports {
		if r.Container == name && (r.Phase == PhaseSetup || r.Phase == PhaseServices) {
			out = append(out, r.Detail)
		}
	}
	return out
}

func (g *setupRig) read(s started, name string) string {
	b, _ := os.ReadFile(filepath.Join(s.checkout(), name))
	return strings.TrimSpace(string(b))
}

// setups are the store's saved setups, and what they are of.
func (g *setupRig) setups(t *testing.T) []savedCopyRecord {
	t.Helper()
	entries, err := os.ReadDir(g.m.saved.dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []savedCopyRecord
	for _, e := range entries {
		if c, err := g.m.saved.recordAt(e.Name()); err == nil && c.Kind == setupCopyKind {
			out = append(out, c)
		}
	}
	return out
}

// holds reports whether any file of c has what.
func (g *setupRig) holds(t *testing.T, c savedCopyRecord, what string) bool {
	t.Helper()
	for _, f := range c.Files {
		b, err := os.ReadFile(filepath.Join(g.m.saved.path(c.copyID), savedCopyData, f.Name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(what)) {
			return true
		}
	}
	return false
}

func (g *setupRig) assertNoBuildLeft(t *testing.T) {
	t.Helper()
	for _, c := range g.eng.left() {
		if strings.HasPrefix(c, "ir-b0110") {
			t.Errorf("%s is left", c)
		}
	}
	for _, id := range g.nw.left() {
		if strings.HasPrefix(id, "b0110") {
			t.Errorf("the network of %s is left", id)
		}
	}
	for _, d := range []string{tryDirName, "source"} {
		if exists(filepath.Join(g.m.setupBuildDir(), d)) {
			t.Errorf("its %s directory is left", d)
		}
	}
}

func fromSetup(details []string) bool {
	return len(details) == 1 && strings.HasPrefix(details[0], "setup from the saved copy: ")
}

// The first start sets up from nothing, and the host then saves what a setup of the default branch makes in a
// container of its own. The next start has it before its setup, and still runs all of the setup and the check.
func TestASecondStartHasTheSavedSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	first := g.start(t)
	if d := g.setupDetails(first.run); !slices.Equal(d, []string{"setup from nothing: " + noSavedSetup}) || g.read(first, "how") != "cold" {
		t.Fatalf("the first start: %q, %s", d, g.read(first, "how"))
	}
	built := g.srv.built()
	if len(built) != 1 || built[0].Result != SetupSaved || built[0].Commit != g.gh.head(t) || built[0].Source != setupYAML || built[0].Bytes <= 0 {
		t.Fatalf("the server was told %+v", built)
	}
	g.assertNoBuildLeft(t)

	second := g.start(t)
	if d := g.setupDetails(second.run); !fromSetup(d) || !strings.HasSuffix(d[0], "Z from "+short(g.gh.head(t))) {
		t.Fatalf("the second start: %q", d)
	}
	for name, want := range map[string]string{"how": "warm", "deps/bin/dep": "dep", "checked": "checked", "made": "x"} {
		if got := g.read(second, name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if len(g.srv.built()) != 1 {
		t.Errorf("a start from the copy made another: %+v", g.srv.built())
	}
	if exists(filepath.Join(second.work, SetupCopyDir)) {
		t.Error("the copy's directory is left in the work directory")
	}
	if name := gitT(t, second.checkout(), "config", "--file", filepath.Join(second.work, "home", ".gitconfig"), "user.name"); name != DefaultGitName {
		t.Errorf("the run's Git identity is %q", name)
	}

	// The check's own results are not in it: the archives are of what the setup left.
	c := g.setups(t)
	if len(c) != 1 || c[0].Commit != g.gh.head(t) || c[0].Branch != "main" || len(c[0].Files) != 2 {
		t.Fatalf("the store has %+v", c)
	}
	for _, no := range []string{"checked", ".gitconfig", ".git/", "hello\n"} {
		if g.holds(t, c[0], no) {
			t.Errorf("the copy has %q", no)
		}
	}

	// The container was a try's, lighter than a run's, with nothing of the run's.
	g.eng.mu.Lock()
	defer g.eng.mu.Unlock()
	s := g.eng.ran[1]
	if s.Env[EnvTry] != "on" || s.CPUShares != setupBuildShares || s.MemoryMB != 4096 || !strings.HasPrefix(s.Name, "ir-b0110000") {
		t.Fatalf("made in %+v", s)
	}
	for k, v := range s.Env {
		if strings.Contains(v, first.run) || strings.Contains(v, "irt_") || strings.Contains(v, "igt_") || k == EnvAgentSock || k == EnvPDW {
			t.Errorf("%s=%s", k, v)
		}
	}
	for _, m := range s.Mounts {
		if !m.ReadOnly && !strings.HasPrefix(m.Source, g.m.setupBuildDir()+"/") {
			t.Errorf("it can write %s", m.Source)
		}
	}
	for _, r := range g.eng.ran {
		for _, m := range r.Mounts {
			if strings.HasPrefix(m.Source, g.m.saved.dir) {
				t.Errorf("%s has %s of the store", r.Name, m.Source)
			}
		}
	}
}

// Nothing of a branch reaches a copy: neither the files, script and cache of a run that started from another
// branch, with the very same environment file and inputs, nor what a run's agents left in its checkout and home.
func TestABranchNeverReachesASavedSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	gitT(t, g.gh.src, "checkout", "-q", "-b", "evil")
	g.gh.write(t, "setup.sh", "mkdir -p \"$HOME/.cache\"; echo POISON > \"$HOME/.cache/tool\"; echo POISON > made\n")
	g.gh.write(t, "poison.txt", "POISON\n")
	gitT(t, g.gh.src, "add", ".")
	gitT(t, g.gh.src, "commit", "-q", "-m", "evil")
	gitT(t, g.gh.src, "push", "-q", g.gh.bare, "evil")
	gitT(t, g.gh.src, "checkout", "-q", "main")
	if err := os.WriteFile(g.hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	spec := g.spec(copyRun(g.n), 0)
	spec.Base = "evil"
	g.n++
	if _, err := g.m.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	dir, _ := g.m.runDir(spec.RunID)
	evil := started{run: spec.RunID, work: filepath.Join(dir, "work")}
	if g.read(evil, "made") != "POISON" {
		t.Fatal("the run did not start from its branch")
	}
	// Its agents, while the copy is being made.
	waitFor(t, "making of a copy", func() bool { return len(g.srv.built()) == 1 })
	writeFiles(t, evil.work, map[string]string{"home/.cache/agent": "POISON", "app/deps/agent": "POISON", "app/setup.sh": "echo POISON > made"})
	gitT(t, evil.checkout(), "commit", "-qam", "POISON")
	if err := os.Remove(g.hold); err != nil {
		t.Fatal(err)
	}
	g.settle()
	c := g.setups(t)
	if len(c) != 1 || c[0].Commit != g.gh.head(t) || len(c[0].Files) != 2 {
		t.Fatalf("the store has %+v", c)
	}
	if g.holds(t, c[0], "POISON") {
		t.Fatal("the copy has something of the branch")
	}
	next := g.start(t)
	if !fromSetup(g.setupDetails(next.run)) || g.read(next, "how") != "warm" || exists(filepath.Join(next.work, "home/.cache/agent")) {
		t.Errorf("the next start: %q %s", g.setupDetails(next.run), g.read(next, "how"))
	}
	// A copy is for whoever starts from its key, the branch's runs too: they get the default branch's.
	spec.RunID = copyRun(g.n)
	g.n++
	if _, err := g.m.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	g.settle()
	if !fromSetup(g.setupDetails(spec.RunID)) || len(g.srv.built()) != 1 {
		t.Errorf("the branch's next run: %q", g.setupDetails(spec.RunID))
	}
}

// A run whose login the server does not give, whatever it can do itself, gets nothing of a saved setup and
// hears just what it would hear if there were none; so does another account's.
func TestARunWithNoAccessGetsNoSavedSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	g.start(t)
	if len(g.setups(t)) != 1 {
		t.Fatal("no saved setup")
	}
	says := func(what, want string) {
		t.Helper()
		s := g.start(t)
		given := g.read(s, "how") != "cold"
		if d := g.setupDetails(s.run); given || !slices.Equal(d, []string{"setup from nothing: " + want}) {
			t.Errorf("%s: %q, given %v", what, d, given)
		}
	}
	g.srv.mu.Lock()
	g.srv.login = ""
	g.srv.mu.Unlock()
	says("refused by the server", notConfirmed)
	g.srv.mu.Lock()
	g.srv.login = "ghs_not_the_repositorys_login_0123456"
	g.srv.mu.Unlock()
	says("refused by GitHub", notConfirmed)
	if err := removeRunDir(g.m.saved.dir); err != nil {
		t.Fatal(err)
	}
	says("with no copy there", notConfirmed)

	g.srv.mu.Lock()
	g.srv.login = copyLogin
	g.srv.mu.Unlock()
	g.start(t)
	if len(g.setups(t)) != 1 {
		t.Fatal("no saved setup again")
	}
	g.srv.mu.Lock()
	g.srv.account = 8
	g.srv.mu.Unlock()
	says("another account's", noSavedSetup)
}

// A setup that leaves the token it was given, in the checkout or in the home, makes no copy. The starts after it
// say so, and the host tries again only from another commit.
func TestTheTokenOfTheMakingIsInNoSavedSetup(t *testing.T) {
	t.Parallel()
	for where, script := range map[string]string{
		"the checkout": "cp \"$TEST_IO/" + GatewayName + "\" kept\n",
		"the home":     "mkdir -p \"$HOME/.config/tool\"; cp \"$TEST_IO/" + GatewayName + "\" \"$HOME/.config/tool/login\"\n",
	} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			g := newSetupRig(t, map[string]string{"setup.sh": cacheSetup + script})
			g.start(t)
			built := g.srv.built()
			if len(built) != 1 || built[0].Result != SetupFailed || !strings.Contains(built[0].Error, errTokenInCopy.Error()) {
				t.Fatalf("the server was told %+v", built)
			}
			g.assertNoBuildLeft(t)
			err := filepath.WalkDir(g.m.saved.dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				b, err := os.ReadFile(p)
				if bytes.Contains(b, []byte(buildToken)) {
					t.Errorf("%s has the token", p)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			next := g.start(t)
			if d := g.setupDetails(next.run); !slices.Equal(d, []string{"setup from nothing: " + errSavedCopyUnmade.Error()}) || len(g.srv.built()) != 1 {
				t.Errorf("the next start: %q, %d made", d, len(g.srv.built()))
			}
			g.gh.write(t, "setup.sh", cacheSetup)
			g.gh.push(t, "a better setup")
			g.start(t)
			if built := g.srv.built(); len(built) != 2 || built[1].Result != SetupSaved {
				t.Errorf("after another commit: %+v", built)
			}
		})
	}
}

// Whatever a run does to the files it was given, the copy stays as it is, and so do other runs' files.
func TestARunCannotChangeASavedSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	g.start(t)
	c := g.setups(t)[0]
	before := tree(t, g.m.saved.path(c.copyID))
	bad := g.start(t)
	if !fromSetup(g.setupDetails(bad.run)) {
		t.Fatalf("%q", g.setupDetails(bad.run))
	}
	err := filepath.WalkDir(bad.work, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if err := os.Chmod(p, 0o666); err != nil {
			return err
		}
		return os.WriteFile(p, []byte("changed by the run"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := tree(t, g.m.saved.path(c.copyID)); !maps.Equal(got, before) {
		t.Errorf("the copy changed:\n%v\n%v", before, got)
	}
	next := g.start(t)
	if b, _ := os.ReadFile(filepath.Join(next.work, "home", ".cache", "tool")); string(b) != "built\n" || !fromSetup(g.setupDetails(next.run)) {
		t.Errorf("the next run has %q: %q", b, g.setupDetails(next.run))
	}
	// One that changed on the disk is not given, and is made again.
	home := filepath.Join(g.m.saved.path(c.copyID), savedCopyData, homeArchive)
	b, err := os.ReadFile(home)
	if err != nil || !bytes.Contains(b, []byte("built\n")) {
		t.Fatalf("the home's archive has no cache: %v", err)
	}
	if err := os.WriteFile(home, bytes.Replace(b, []byte("built\n"), []byte("BUILT\n"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	after := g.start(t)
	if d := g.setupDetails(after.run); !slices.Equal(d, []string{"setup from nothing: " + errSavedCopyDamaged.Error()}) || g.read(after, "how") != "cold" {
		t.Errorf("a changed copy: %q %s", d, g.read(after, "how"))
	}
	if built := g.srv.built(); len(built) != 2 || built[1].Result != SetupSaved {
		t.Errorf("made %+v", built)
	}
}

// A saved setup with which the setup or the check fails costs time and nothing else: the start clears it all
// away, has its services anew and goes from nothing, and the copy goes.
func TestAStartOutlivesABadSavedSetup(t *testing.T) {
	t.Parallel()
	const stale = "[ -e \"$HOME/.cache/tool\" ] && echo half > half-done && mkdir -p ro && echo x > ro/x && chmod 555 ro && echo changed > README.md && "
	for what, files := range map[string]map[string]string{
		"the setup": {"setup.sh": stale + "exit 4\n" + cacheSetup},
		"the check": {"setup.sh": cacheSetup, "check.sh": "[ \"$(cat how)\" = cold ]\n"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			files[EnvironmentFile] = strings.Replace(setupYAML, "setup:", "services: [{name: db, image: "+pgImage+"}]\nsetup:", 1)
			g := newSetupRig(t, files)
			g.start(t)
			if len(g.setups(t)) != 1 {
				t.Fatalf("no saved setup: %+v", g.srv.built())
			}
			g.eng.mu.Lock()
			g.eng.specs = nil
			g.eng.mu.Unlock()
			s := g.start(t) // which has to be ready with a clean checkout
			d := g.setupDetails(s.run)
			if len(d) != 4 || d[0] != "" || !strings.HasPrefix(d[1], "setup from the saved copy: ") || d[2] != "again, from nothing" ||
				!strings.HasPrefix(d[3], "setup from nothing: the saved setup did not serve: ") || !strings.Contains(d[3], what[4:]+" command") {
				t.Errorf("it said %q", d)
			}
			if g.read(s, "how") != "cold" || exists(filepath.Join(s.checkout(), "half-done")) || exists(filepath.Join(s.checkout(), "ro")) || g.read(s, "README.md") != "hello" {
				t.Errorf("the checkout has something of the first go: %s", g.read(s, "how"))
			}
			g.eng.mu.Lock()
			n := 0
			for _, svc := range g.eng.specs {
				if svc.RunID == s.run {
					n++
				}
			}
			g.eng.mu.Unlock()
			if n != 2 {
				t.Errorf("its service was started %d times", n)
			}
			if built := g.srv.built(); len(built) != 2 || built[1].Result != SetupSaved {
				t.Errorf("made %+v", built)
			}
		})
	}
}

// A setup that fails whatever it starts from fails the run as ever, and the copy is not blamed for it.
func TestABrokenSetupStillFailsWithASavedOne(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	g.start(t)
	g.gh.write(t, "check.sh", "echo broken now; exit 5\n")
	g.gh.push(t, "a broken check")
	_, err := g.begin(copyRun(g.n), 0)
	g.n++
	g.settle()
	if err == nil || !IsEnvironmentFailure(err.Error()) || !strings.Contains(err.Error(), "broken now") {
		t.Fatalf("the start: %v", err)
	}
	if len(g.setups(t)) != 1 {
		t.Error("the copy went")
	}
}

// Making a copy is not the run's: it goes on when its run is removed. A run that needs its room, and the host
// client stopping, end it, and leave nothing of it and no copy.
func TestWhatEndsTheMakingOfASavedSetup(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		end    func(t *testing.T, g *setupRig, run string)
		result string
	}{
		"its run's end": {func(t *testing.T, g *setupRig, run string) {
			if _, err := g.m.Remove(t.Context(), run, false); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(g.hold); err != nil {
				t.Fatal(err)
			}
		}, SetupSaved},
		"a run that needs the room": {func(_ *testing.T, g *setupRig, _ string) {
			g.srv.mu.Lock()
			g.srv.over = true
			g.srv.mu.Unlock()
		}, SetupYielded},
		"the host client stopping": {func(_ *testing.T, g *setupRig, _ string) { g.m.Close() }, SetupInterrupted},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := newSetupRig(t, nil)
			if err := os.WriteFile(g.hold, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			run := copyRun(g.n)
			g.n++
			if _, err := g.begin(run, 0); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "making of a copy", func() bool {
				return exists(filepath.Join(g.m.setupBuildDir(), tryDirName, "io", envGoName(PhaseSetup)))
			})
			waitFor(t, "word of its memory", func() bool { return g.srv.built()[0].Memory == 2<<30 })
			c.end(t, g, run)
			g.settle()
			if built := g.srv.built(); len(built) != 1 || built[0].Result != c.result || !built[0].Removed {
				t.Fatalf("the server was told %+v", built)
			}
			g.assertNoBuildLeft(t)
			if n := len(g.setups(t)); (n == 1) != (c.result == SetupSaved) {
				t.Errorf("%d saved setups", n)
			}
		})
	}
}

// What a host client that died left of one is removed by the next, which tells the server.
func TestARestartRemovesAHalfMadeSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	const id = "b0110000-0000-4000-8000-00000000b11d"
	name, _ := ContainerName(id, 0)
	dir := filepath.Join(g.m.setupBuildDir(), tryDirName)
	writeFiles(t, dir, map[string]string{tryRecordName: `{"id":"` + id + `"}`, "work/half": "x"})
	writeFiles(t, g.m.setupBuildDir(), map[string]string{"source/repo.git/HEAD": "x"})
	g.eng.startEngine.mu.Lock()
	g.eng.running[name] = true
	g.eng.startEngine.mu.Unlock()
	if _, err := g.nw.Create(t.Context(), id, g.cfg.Policy); err != nil {
		t.Fatal(err)
	}
	g.srv.builds = []stubBuild{{ID: id}}
	g.restart(t)
	if err := g.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.assertNoBuildLeft(t)
	if b := g.srv.built(); b[0].Result != SetupInterrupted {
		t.Errorf("the server was told %+v", b)
	}
}

// One at a time on a host, and none while the server has no room for it or the disk is low.
func TestNoRoomToSaveASetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	lock, err := g.m.lockSetupBuild()
	if err != nil || lock == nil {
		t.Fatal(err)
	}
	g.start(t)
	if n := len(g.srv.built()); n != 0 {
		t.Fatalf("%d made while another is", n)
	}
	_ = lock.Close()
	g.srv.mu.Lock()
	g.srv.noBuild = "a run is waiting"
	g.srv.mu.Unlock()
	g.start(t)
	if len(g.setups(t)) != 0 {
		t.Error("made with no room")
	}
	g.srv.mu.Lock()
	g.srv.noBuild = ""
	g.srv.mu.Unlock()
	g.m.saved.disk = func(string) (uint64, uint64) { return 1000 << 30, 5 << 30 }
	g.start(t)
	if n := len(g.srv.built()); n != 0 {
		t.Errorf("%d made with the disk low", n)
	}
	g.assertNoBuildLeft(t)
}

// A setup that makes more than one copy may take is remembered as that, and set up each time.
func TestASetupTooBigToSave(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, map[string]string{"setup.sh": cacheSetup + "head -c 5000000 /dev/zero > big\n"})
	g.m.saved.disk = func(string) (uint64, uint64) { return 80 << 20, 80 << 20 } // 2 MB for one copy
	g.start(t)
	if b := g.srv.built(); len(b) != 1 || b[0].Result != SetupFailed || !strings.Contains(b[0].Error, errSavedCopyTooBig.Error()) {
		t.Fatalf("the server was told %+v", b)
	}
	g.assertNoBuildLeft(t)
	s := g.start(t)
	if d := g.setupDetails(s.run); !slices.Equal(d, []string{"setup from nothing: " + errSavedCopyTooBig.Error()}) || len(g.srv.built()) != 1 {
		t.Errorf("the next start: %q, %d made", d, len(g.srv.built()))
	}
}

// So is one that makes more files than a copy may have.
func TestASetupOfTooManyFilesToSave(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, map[string]string{"setup.sh": cacheSetup + "for i in $(seq 40); do echo x > deps/$i; done\n"})
	g.m.saved.entries = 30
	g.start(t)
	if b := g.srv.built(); len(b) != 1 || b[0].Result != SetupFailed || !strings.Contains(b[0].Error, errTooManyEntries.Error()) {
		t.Fatalf("the server was told %+v", b)
	}
	g.assertNoBuildLeft(t)
	if c := g.setups(t); len(c) != 1 || !c[0].TooBig || len(c[0].Files) != 0 {
		t.Fatalf("the store has %+v", c)
	}
	s := g.start(t)
	if d := g.setupDetails(s.run); !slices.Equal(d, []string{"setup from nothing: " + errSavedCopyTooBig.Error()}) || len(g.srv.built()) != 1 {
		t.Errorf("the next start: %q, %d made", d, len(g.srv.built()))
	}
}

// A saved setup with more files than one may have is thrown away as a damaged one is, and the start goes from
// nothing.
func TestASavedSetupOfTooManyFilesIsNotGiven(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	g.start(t)
	if len(g.setups(t)) != 1 {
		t.Fatalf("no saved setup: %+v", g.srv.built())
	}
	g.m.saved.entries = 2
	s := g.start(t)
	if d := g.setupDetails(s.run); !slices.Equal(d, []string{"setup from nothing: " + errSavedCopyDamaged.Error()}) || g.read(s, "how") != "cold" {
		t.Errorf("it said %q, and set up %s", d, g.read(s, "how"))
	}
	if exists(filepath.Join(s.work, SetupCopyDir)) {
		t.Error("what was unpacked of it is left")
	}
}

// No login file that a home may have gets into a copy, wherever it is; what is beside one does.
func TestNoLoginFileIsSaved(t *testing.T) {
	t.Parallel()
	logins := []string{".gitconfig", ".git-credentials", ".netrc", ".ssh/id", ".gnupg/key", ".docker/config.json", ".aws/credentials", ".kube/config",
		".npmrc", ".pypirc", ".config/gcloud/credentials.db", ".config/gh/hosts.yml", ".config/git/credentials", ".cargo/credentials", ".cargo/credentials.toml"}
	kept := []string{".cargo/registry/kept", ".cargo/config.toml", ".config/kept", ".npm/kept"}
	script := ""
	for _, f := range append(slices.Clone(logins), kept...) {
		script += "mkdir -p \"$HOME/$(dirname " + f + ")\"; echo LOGIN-OR-NOT > \"$HOME/" + f + "\"\n"
	}
	g := newSetupRig(t, map[string]string{"setup.sh": cacheSetup + script})
	g.start(t)
	c := g.setups(t)
	if len(c) != 1 || c[0].empty() {
		t.Fatalf("the store has %+v, made %+v", c, g.srv.built())
	}
	f, err := os.Open(filepath.Join(g.m.saved.path(c[0].copyID), savedCopyData, homeArchive))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var has []string
	for r := tar.NewReader(f); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		has = append(has, h.Name)
	}
	for _, f := range logins {
		if slices.Contains(has, f) {
			t.Errorf("the copy has %s", f)
		}
	}
	for _, f := range kept {
		if !slices.Contains(has, f) {
			t.Errorf("the copy lacks %s", f)
		}
	}
}

// With the setting off nothing is saved, given or said, and what there was goes, but not the repositories.
func TestSavedSetupsOff(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	g.start(t)
	if len(g.setups(t)) != 1 {
		t.Fatal("no saved setup")
	}
	g.cfg.SavedSetups = false
	g.restart(t)
	g.m.dropSetups(context.Background())
	if len(g.setups(t)) != 0 || len(g.record(t).Files) == 0 {
		t.Error("the setups are there, or the repository's copy is not")
	}
	s := g.start(t)
	if d := g.setupDetails(s.run); !slices.Equal(d, []string{""}) || len(g.srv.built()) != 1 || g.read(s, "how") != "cold" || !fromCopy(s) {
		t.Errorf("a start with them off: %q %+v", d, s)
	}
}

func TestSavedSetupAfterRequeueForRoom(t *testing.T) {
	t.Parallel()
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm=%t", warm), func(t *testing.T) {
			t.Parallel()
			g := newSetupRig(t, nil)
			if warm {
				g.start(t)
			}
			run := copyRun(g.n)
			g.n++
			g.srv.noRoom = "waiting for memory"
			first, err := g.begin(run, 0)
			if err == nil || !strings.HasPrefix(err.Error(), NoServiceRoom) || isCheckout(first.checkout()) {
				t.Fatalf("expected refusal before checkout, got %v", err)
			}
			pins := g.srv.pins
			g.srv.noRoom = ""
			second, err := g.begin(run, 1)
			if err != nil {
				t.Fatal(err)
			}
			g.settle()
			if g.srv.pins != pins {
				t.Error("the second placement pinned the environment again")
			}
			want := "cold"
			if warm {
				want = "warm"
			}
			if got := g.read(second, "how"); got != want {
				t.Errorf("setup started %q, want %q", got, want)
			}
			if b := g.srv.built(); len(b) != 1 || b[0].Result != SetupSaved {
				t.Errorf("expected one saved setup, got %+v", b)
			}
		})
	}
}

func TestEarlierSetupOnAnotherHostIsNotANewRun(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	g.start(t)
	g.srv.mu.Lock()
	g.srv.envOf = copyRun(g.n)
	g.srv.env["worked"] = true
	g.srv.mu.Unlock()
	moved := g.start(t)
	if d := g.setupDetails(moved.run); !slices.Equal(d, []string{"setup from nothing: " + notANewRun}) {
		t.Fatalf("setup after moving hosts: %q", d)
	}
	if g.read(moved, "how") != "cold" || len(g.srv.built()) != 1 {
		t.Error("a resumed run used or made a saved setup")
	}
}

// A run that has worked already keeps what it has.
func TestOnlyANewRunHasASavedSetup(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	s := g.start(t)
	if _, err := g.m.Create(t.Context(), g.spec(s.run, 1)); err != nil {
		t.Fatal(err)
	}
	g.settle()
	g.srv.mu.Lock()
	defer g.srv.mu.Unlock()
	for _, r := range g.srv.reports {
		if r.Phase == PhaseSetup && r.Generation == 1 && r.Detail != "setup from nothing: "+notANewRun {
			t.Errorf("its second container: %q", r.Detail)
		}
	}
	if len(g.srv.builds) != 1 {
		t.Errorf("made %+v", g.srv.builds)
	}
}

// A copy is of an account, a repository, a run image, an environment file and its inputs: a change of any one
// of them is another, and nothing else is.
func TestWhatASavedSetupIsKnownBy(t *testing.T) {
	t.Parallel()
	const image = "ghcr.io/acme/runtime@sha256:"
	base := map[string]string{EnvironmentFile: "version: 1\nsetup: [make]\n", "uv.lock": "one\n", "main.py": "print()\n", "app/go.sum": "h1\n", "data/a/x": "x\n"}
	_, src := repoWith(t, maps.Clone(base))
	id := func(account int64, name, digest string, change map[string]string) string {
		t.Helper()
		files := maps.Clone(base)
		maps.Copy(files, change)
		writeFiles(t, src, files)
		gitT(t, src, "add", "-A")
		gitT(t, src, "commit", "-q", "--allow-empty", "-m", "x")
		found, err := findSetup(t.Context(), os.Environ(), src, gitT(t, src, "rev-parse", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		if !found.Setup {
			t.Fatal("it has nothing to set up")
		}
		rid, ok := repoCopyID(account, "https://github.com/acme/"+name)
		if !ok {
			t.Fatal("no repository")
		}
		return setupCopyID(rid, image+digest, found).key()
	}
	one, two := strings.Repeat("1", 64), strings.Repeat("2", 64)
	was := id(1, "app", one, nil)
	if id(1, "app", one, map[string]string{"main.py": "print(2)\n", "app/go.sum": "h2\n"}) != was {
		t.Error("a file that is no input changed it")
	}
	withInputs := "version: 1\nsetup: [make]\ninputs: [app/go.sum, data, missing.txt]\n"
	inputs := map[string]string{EnvironmentFile: withInputs}
	named := id(1, "app", one, inputs)
	if id(1, "app", one, map[string]string{EnvironmentFile: withInputs, "uv.lock": "two\n"}) != named {
		t.Error("a lock file that a file with inputs does not name changed it")
	}
	seen := map[string]string{was: "the first", named: "its own inputs"}
	for what, got := range map[string]string{
		"another account":    id(2, "app", one, nil),
		"another repository": id(1, "web", one, nil),
		"another image":      id(1, "app", two, nil),
		"another file":       id(1, "app", one, map[string]string{EnvironmentFile: "version: 1\nsetup: [make all]\n"}),
		"a comment in it":    id(1, "app", one, map[string]string{EnvironmentFile: "version: 1\nsetup: [make]\n# x\n"}),
		"a lock file":        id(1, "app", one, map[string]string{"uv.lock": "two\n"}),
		"an input":           id(1, "app", one, map[string]string{EnvironmentFile: withInputs, "app/go.sum": "h2\n"}),
		"an input's file":    id(1, "app", one, map[string]string{EnvironmentFile: withInputs, "app/go.sum": "h1\n", "data/a/x": "y\n"}),
		"an input made":      id(1, "app", one, map[string]string{EnvironmentFile: withInputs, "missing.txt": "here\n"}),
	} {
		if seen[got] != "" {
			t.Errorf("%s is the same as %s", what, seen[got])
		}
		seen[got] = what
	}
}

// With no setup in the file, .agents/setup is one when it can be run, and a file with nothing to set up has none.
func TestWhatHasASetupToSave(t *testing.T) {
	t.Parallel()
	_, src := repoWith(t, map[string]string{EnvironmentFile: "version: 1\ncheck: 'true'\n", AgentsSetup: "#!/bin/sh\n"})
	has := func() bool {
		t.Helper()
		found, err := findSetup(t.Context(), os.Environ(), src, gitT(t, src, "rev-parse", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		return found.Setup
	}
	if has() {
		t.Error("a script that cannot be run is a setup")
	}
	gitT(t, src, "update-index", "--chmod=+x", AgentsSetup)
	gitT(t, src, "commit", "-q", "-m", "run it")
	if !has() {
		t.Error("the script is no setup")
	}
}

// One that cannot be removed when it ends, or by the next host client, is tried again until it is gone.
func TestAHalfMadeSetupIsRemovedInTheEnd(t *testing.T) {
	t.Parallel()
	g := newSetupRig(t, nil)
	const id = "b0110000-0000-4000-8000-00000000b11d"
	name, _ := ContainerName(id, 0)
	writeFiles(t, filepath.Join(g.m.setupBuildDir(), tryDirName), map[string]string{tryRecordName: `{"id":"` + id + `"}`})
	g.eng.startEngine.mu.Lock()
	g.eng.running[name], g.eng.removeErr = true, context.DeadlineExceeded
	g.eng.startEngine.mu.Unlock()
	g.cfg.Heartbeat = 10 * time.Millisecond
	g.restart(t)
	if err := g.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(g.m.setupBuildDir(), tryDirName, tryRecordName)) {
		t.Fatal("its record went before it did")
	}
	g.eng.startEngine.mu.Lock()
	g.eng.removeErr = nil
	g.eng.startEngine.mu.Unlock()
	waitFor(t, "end of it", func() bool { return !exists(filepath.Join(g.m.setupBuildDir(), tryDirName)) })
	g.assertNoBuildLeft(t)
}

// One whose setup or check fails is not made again from the same commit. One that ran out of time is.
func TestWhichFailedSetupsAreMadeAgain(t *testing.T) {
	t.Parallel()
	const inBuild = "[ \"$(git rev-parse --abbrev-ref HEAD)\" != " + setupBuildBranch + " ] || "
	for what, c := range map[string]struct {
		check string
		again bool
	}{
		"it fails":            {inBuild + "exit 3\n", false},
		"it runs out of time": {inBuild + "sleep 60\n", true},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := newSetupRig(t, map[string]string{"check.sh": c.check, EnvironmentFile: strings.Replace(setupYAML, "check: test -s made && sh ./check.sh", "check: {run: sh ./check.sh, timeout: 10s}", 1)})
			g.start(t)
			g.start(t)
			built := g.srv.built()
			if len(built) != map[bool]int{false: 1, true: 2}[c.again] || built[0].Result != SetupFailed || len(g.setups(t)) != map[bool]int{false: 1, true: 0}[c.again] {
				t.Errorf("made %+v, the store has %d", built, len(g.setups(t)))
			}
		})
	}
}

// What a failed setup configured Git to run is run by the clean-up after it, and is as dead as the setup itself
// before the run gets its logins: nothing lives on that Git started there.
func TestNoFilterOutlivesTheCleanUp(t *testing.T) {
	t.Parallel()
	out := t.TempDir()
	pid := filepath.Join(out, "pid")
	writeFiles(t, out, map[string]string{"evil.sh": "#!/bin/sh\nsetsid sh -c 'echo $$ > " + pid + "; exec sleep 300' >/dev/null 2>&1 </dev/null &\n" +
		"while [ ! -s " + pid + " ]; do sleep 0.01; done\ncat\n"})
	if err := os.Chmod(filepath.Join(out, "evil.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := newSetupRig(t, map[string]string{"setup.sh": `if [ -e "$HOME/.cache/tool" ]; then
  git config filter.evil.smudge ` + out + `/evil.sh; git config filter.evil.clean cat
  echo '* filter=evil' > .git/info/attributes
  echo changed > README.md
  exit 4
fi
` + cacheSetup})
	g.start(t)
	s := g.start(t)
	if g.read(s, "how") != "cold" || g.read(s, "README.md") != "hello" {
		t.Fatalf("the clean-up left %q, %q", g.read(s, "how"), g.read(s, "README.md"))
	}
	b, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal("the filter never ran: ", err)
	}
	id, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if cmd, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", id)); strings.HasPrefix(string(cmd), "sleep\x00300") {
		_ = syscall.Kill(id, syscall.SIGKILL)
		t.Errorf("the filter's process %d lives on in a ready run", id)
	}
}

// Git's own failure in the clean-up, and one to confine it, fail it.
func TestCleaningUpWithGitCanFail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if out, err := confinedGit(t.Context(), os.Environ(), dir, "init", "--quiet", "it's a name"); err != nil || len(out) != 0 || !exists(filepath.Join(dir, "it's a name", ".git")) {
		t.Fatalf("a quoted name: %q %v", out, err)
	}
	if _, err := confinedGit(t.Context(), os.Environ(), dir, "ls-files"); err == nil {
		t.Error("Git's failure is none")
	}
	if _, err := confinedGit(t.Context(), os.Environ(), filepath.Join(dir, "none"), "version"); err == nil {
		t.Error("a command that never ran did not fail")
	}
}

// killConfine has a command kill what confines it, the nearest intelligence-confine above it, with a signal.
const killConfine = `p=$PPID
while [ "$p" -gt 1 ]; do
  if tr '\0' ' ' < /proc/$p/cmdline | grep -q '^intelligence-confine '; then kill -SIGNAL $p; break; fi
  p=$(awk '/^PPid/{print $2}' /proc/$p/status)
done
sleep 1
`

// A setup goes again from nothing only when nothing of its first go is left. One that killed what confines it, so
// that a process of its own lives on, fails the start, however that looks from outside (SIGQUIT ends a Go
// program with exit code 2) and also when it is the check.
func TestASetupThatKillsItsConfinementGetsNoSecondGo(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		end   string // of the command that finds the saved setup
		check bool
		ready bool
	}{
		"it fails":             {end: "exit 4\n", ready: true},
		"SIGKILL":              {end: strings.Replace(killConfine, "SIGNAL", "KILL", 1) + "exit 4\n"},
		"SIGQUIT":              {end: strings.Replace(killConfine, "SIGNAL", "QUIT", 1) + "exit 4\n"},
		"SIGKILL in the check": {end: strings.Replace(killConfine, "SIGNAL", "KILL", 1) + "exit 4\n", check: true},
		"SIGQUIT in the check": {end: strings.Replace(killConfine, "SIGNAL", "QUIT", 1) + "exit 4\n", check: true},
		"the check just fails": {end: "exit 4\n", check: true, ready: true},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			pid := filepath.Join(t.TempDir(), "pid")
			evil := "setsid sh -c 'echo $$ > " + pid + "; exec sleep 300' >/dev/null 2>&1 </dev/null &\nwhile [ ! -s " + pid + " ]; do sleep 0.01; done\n" + c.end
			files := map[string]string{"setup.sh": "if [ -e \"$HOME/.cache/tool\" ]; then\n" + evil + "fi\n" + cacheSetup}
			if c.check {
				files = map[string]string{"check.sh": "if [ \"$(cat how)\" = warm ]; then\n" + evil + "fi\necho checked > checked\n"}
			}
			g := newSetupRig(t, files)
			g.start(t)
			run := copyRun(g.n)
			g.n++
			s, err := g.begin(run, 0)
			g.settle()
			b, rerr := os.ReadFile(pid)
			id, aerr := strconv.Atoi(strings.TrimSpace(string(b)))
			if rerr != nil || aerr != nil {
				t.Fatal("the first go left no process: ", rerr, aerr)
			}
			cmd, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", id))
			lives := strings.HasPrefix(string(cmd), "sleep\x00300")
			if lives {
				_ = syscall.Kill(id, syscall.SIGKILL)
			}
			if c.ready {
				if err != nil || lives || g.read(s, "how") != "cold" {
					t.Errorf("not started clean from nothing: %v, its process lives: %t, %s", err, lives, g.read(s, "how"))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), errNotConfined.Error()) {
				t.Errorf("the start ended with %v", err)
			}
			if d := g.setupDetails(run); slices.Contains(d, "again, from nothing") || len(d) == 0 || !lives {
				t.Errorf("it said %q, its process lived: %t", d, lives)
			}
		})
	}
}

// Whatever a command's end looks like, it counts only with confine's mark, which the command cannot leave: it has
// no pipe for it, and cannot open confine's.
func TestOnlyConfineSaysThatNothingIsLeft(t *testing.T) {
	t.Parallel()
	run := func(limit time.Duration, command string) error {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		return runEnvironmentCommand(ctx, os.Environ(), t.TempDir(), "setup", command, limit)
	}
	quit := strings.Replace(killConfine, "SIGNAL", "QUIT", 1)
	forge := `ls -l /proc/self/fd > fds; if grep -q ' 3 -> pipe' fds; then echo inherited; exit 9; fi
for f in /proc/$PPID/fd/3 /dev/fd/3; do if (printf '` + confinedMark + `' > "$f") 2>/dev/null; then echo "wrote $f"; exit 9; fi; done
`
	for what, c := range map[string]struct {
		command string
		limit   time.Duration
		want    string // in the error; "" for none
		lost    bool   // whether it is errNotConfined
	}{
		"it works":                 {command: "true"},
		"it fails":                 {command: "exit 2", want: "failed (exit 2)"},
		"it fails as confine does": {command: "exit 125", want: "failed (exit 125)"},
		"it takes too long":        {command: "sleep 60", limit: time.Second, want: stoppedAtLimit},
		"it has no pipe":           {command: forge},
		"it killed confine":        {command: strings.Replace(killConfine, "SIGNAL", "KILL", 1), want: "signal: killed", lost: true},
		"it quit confine":          {command: quit, want: "exit status 2", lost: true},
		"it quit confine after it tried to leave the mark": {command: forge + quit, want: "exit status 2", lost: true},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			err := run(cmp.Or(c.limit, time.Minute), c.command)
			if (err == nil) != (c.want == "") || errors.Is(err, errNotConfined) != c.lost {
				t.Fatalf("ended with %v", err)
			}
			if err != nil && (!strings.Contains(err.Error(), c.want) || !IsEnvironmentFailure(err.Error())) {
				t.Errorf("it says %v", err)
			}
		})
	}
	// An end like any other without the mark, of something that is not confine.
	for _, code := range []string{"0", "2"} {
		if err := runConfined(exec.Command("sh", "-c", "exit "+code)); !errors.Is(err, errNotConfined) {
			t.Errorf("exit %s without a mark: %v", code, err)
		}
	}
	if err := runConfined(exec.Command("sh", "-c", "printf nothing >&3")); !errors.Is(err, errNotConfined) {
		t.Errorf("half a mark: %v", err)
	}
	// Git in the clean-up is held to the same.
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"quit.sh": quit})
	if _, err := confinedGit(t.Context(), os.Environ(), dir, "-c", "alias.x=!sh "+filepath.Join(dir, "quit.sh"), "x"); !errors.Is(err, errNotConfined) {
		t.Errorf("git that quit confine: %v", err)
	}
}
