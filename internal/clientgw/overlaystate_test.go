package clientgw

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// profileOverlay is an Overlay of a T3 Code profile that exists but holds nothing yet.
func profileOverlay(t *testing.T) *Overlay {
	t.Helper()
	dir := t.TempDir()
	certPEM, _ := testCA(t)
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	prof := filepath.Join(dir, "profile")
	mkdir(t, prof)
	root := filepath.Join(dir, "overlay")
	return &Overlay{Source: prof, Path: filepath.Join(root, "gemini"), AppData: "antigravity-acp",
		Roots: filepath.Join(root, "roots.pem"), BaseRoots: ca, CA: ca}
}

// sides are name's two places: in the overlay's app data directory and in the profile's.
func sides(o *Overlay, name string) (over, prof string) {
	return filepath.Join(o.Path, o.AppData, name), filepath.Join(o.Source, o.AppData, name)
}

func mkdir(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// split makes what agy left behind before the profile had the directories: real ones, with work in
// them, in the overlay only.
func split(t *testing.T, o *Overlay, names ...string) {
	t.Helper()
	mkdir(t, filepath.Join(o.Source, o.AppData))
	for _, n := range names {
		over, _ := sides(o, n)
		write(t, filepath.Join(over, "id", "work"), n)
	}
}

// build runs BuildOverlay, which must succeed and leave the placeholder whatever the state was, and
// returns its notes.
func build(t *testing.T, o *Overlay) string {
	t.Helper()
	c := *o
	c.Notes = nil
	if err := BuildOverlay(&c, testToken, time.Now()); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(o.Path, o.AppData, agyTokenFile)); err != nil || !strings.Contains(string(b), testToken) {
		t.Fatalf("placeholder: %v", err)
	}
	return strings.Join(c.Notes, "\n")
}

// wantShared fails unless name is a real 0700 directory in the profile, linked from the overlay.
func wantShared(t *testing.T, o *Overlay, name string) {
	t.Helper()
	over, prof := sides(o, name)
	if st, err := os.Lstat(prof); err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		t.Fatalf("%s in the profile: %v %v", name, st, err)
	}
	if target, err := os.Readlink(over); err != nil || target != prof {
		t.Fatalf("%s in the overlay: link %q %v", name, target, err)
	}
}

// tree lists what is under the overlay and the profile (type, mode, link target, contents), but for
// what every start rewrites.
func tree(t *testing.T, o *Overlay) string {
	t.Helper()
	var out strings.Builder
	for _, root := range []string{o.Path, o.Source} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Name() == agyTokenFile {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				return err
			}
			body := ""
			switch {
			case d.Type()&fs.ModeSymlink != 0:
				body, err = os.Readlink(p)
			case d.Type().IsRegular():
				var b []byte
				b, err = os.ReadFile(p)
				body = string(b)
			}
			fmt.Fprintf(&out, "%s %v %q\n", p, st.Mode(), body)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

// TestFakeAgy is no test: startAgy runs it as a process named agy that stays until its stdin ends.
func TestFakeAgy(t *testing.T) {
	if os.Getenv("CLIENTGW_FAKE_AGY") == "" {
		return
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// startAgy starts a process with argv0 name, args and env, in dir, and returns what ends it.
func startAgy(t *testing.T, name, dir string, env []string, args ...string) (stop func()) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Args = append([]string{name, "-test.run=^TestFakeAgy$", "acp"}, args...)
	cmd.Env = append([]string{"CLIENTGW_FAKE_AGY=1"}, env...)
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		_ = in.Close()
		_, _ = io.Copy(io.Discard, out)
		_ = cmd.Wait()
	})
	t.Cleanup(stop)
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("fake agy: %q %v", line, err)
	}
	return stop
}

// A new T3 Code profile has no brain or conversations. T3 Code reads both from the profile and
// follows no link there, so they must be real there before agy makes them in the overlay.
func TestBuildOverlayFreshProfile(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, o *Overlay){
		"no profile":         func(t *testing.T, o *Overlay) { _ = os.Remove(o.Source) },
		"empty profile":      func(*testing.T, *Overlay) {},
		"no state yet":       func(t *testing.T, o *Overlay) { write(t, filepath.Join(o.Source, o.AppData, "settings.json"), "{}") },
		"only conversations": func(t *testing.T, o *Overlay) { _, p := sides(o, "conversations"); mkdir(t, p) },
		"other app data":     func(_ *testing.T, o *Overlay) { o.AppData = agyDefaultAppData },
		"links to deleted directories": func(t *testing.T, o *Overlay) {
			for _, n := range []string{"brain", "conversations"} {
				over, prof := sides(o, n)
				symlink(t, prof, over)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := profileOverlay(t)
			setup(t, o)
			for range 2 {
				if note := build(t, o); note != "" {
					t.Fatalf("note = %q", note)
				}
				wantShared(t, o, "brain")
				wantShared(t, o, "conversations")
			}
			over, prof := sides(o, "brain")
			write(t, filepath.Join(over, "id", "members.json"), "[]")
			if _, err := os.Stat(filepath.Join(prof, "id", "members.json")); err != nil {
				t.Fatalf("what agy writes is not in the profile: %v", err)
			}
		})
	}
}

// An overlay of the home directory (no --gemini-dir or GEMINI_HOME) is no T3 Code profile: nothing
// is made in the user's own ~/.gemini.
func TestBuildOverlayHomeMakesNoState(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	o.Home, o.AppData = true, agyDefaultAppData
	if err := BuildOverlay(o, testToken, time.Now()); err != nil || len(o.Notes) != 0 {
		t.Fatalf("%v %q", err, o.Notes)
	}
	if es, err := os.ReadDir(o.Source); err != nil || len(es) != 0 {
		t.Fatalf("home = %v %v", es, err)
	}
}

// Directories agy made in the overlay move into the profile, with their contents and closed to
// others, and the overlay links to them. worktrees stays: Git worktrees hold its absolute path.
func TestBuildOverlayMovesSplitState(t *testing.T) {
	t.Parallel()
	for name, names := range map[string][]string{"both": {"brain", "conversations"}, "one": {"brain"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := profileOverlay(t)
			split(t, o, append(names, "worktrees")...)
			real := filepath.Join(o.Source, o.AppData, agyTokenFile)
			write(t, real, `{"token":{"access_token":"real-access"}}`)
			over, prof := sides(o, "brain")
			if err := os.Chmod(over, 0o755); err != nil {
				t.Fatal(err)
			}
			if note := build(t, o); note != "" {
				t.Fatalf("note = %q", note)
			}
			wantShared(t, o, "brain")
			wantShared(t, o, "conversations")
			if b, err := os.ReadFile(filepath.Join(prof, "id", "work")); err != nil || string(b) != "brain" {
				t.Fatalf("moved work: %q %v", b, err)
			}
			wt, wtProf := sides(o, "worktrees")
			if st, err := os.Lstat(wt); err != nil || !st.IsDir() {
				t.Fatalf("worktrees: %v %v", st, err)
			}
			if _, err := os.Lstat(wtProf); !os.IsNotExist(err) {
				t.Fatalf("worktrees in the profile: %v", err)
			}
			if b, _ := os.ReadFile(real); !strings.Contains(string(b), "real-access") {
				t.Fatal("the real token file changed")
			}
			before := tree(t, o)
			if note := build(t, o); note != "" || tree(t, o) != before {
				t.Fatalf("a second start changed it: %q", note)
			}
		})
	}
}

// A start killed before the exchange leaves, in the profile, a link that names itself. The next
// start finishes the work, or clears the link when there is nothing to move.
func TestBuildOverlayAfterKilledMove(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	split(t, o, "brain")
	_, brain := sides(o, "brain")
	symlink(t, brain, brain)
	over, conv := sides(o, "conversations")
	symlink(t, conv, conv)
	symlink(t, conv, over)
	if note := build(t, o); note != "" {
		t.Fatalf("note = %q", note)
	}
	wantShared(t, o, "brain")
	wantShared(t, o, "conversations")
	if b, _ := os.ReadFile(filepath.Join(brain, "id", "work")); string(b) != "brain" {
		t.Fatalf("moved work = %q", b)
	}
}

// Anything but the known states is left exactly as it is, both directories of it, with a note; agy
// still starts.
func TestBuildOverlayConflict(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, o *Overlay, over, prof string){
		"real on both sides": func(t *testing.T, _ *Overlay, over, prof string) {
			write(t, filepath.Join(over, "a"), "overlay")
			write(t, filepath.Join(prof, "a"), "profile")
		},
		"empty on both sides":     func(t *testing.T, _ *Overlay, over, prof string) { mkdir(t, over, prof) },
		"overlay links elsewhere": func(t *testing.T, _ *Overlay, over, _ string) { symlink(t, t.TempDir(), over) },
		"overlay dangling link": func(t *testing.T, o *Overlay, over, _ string) {
			symlink(t, filepath.Join(o.Source, "gone"), over)
		},
		"overlay file":  func(t *testing.T, _ *Overlay, over, _ string) { write(t, over, "x") },
		"profile file":  func(t *testing.T, _ *Overlay, over, prof string) { mkdir(t, over); write(t, prof, "x") },
		"profile link":  func(t *testing.T, o *Overlay, over, prof string) { mkdir(t, over); symlink(t, o.Source, prof) },
		"dangling link": func(t *testing.T, o *Overlay, over, prof string) { mkdir(t, over); symlink(t, "gone", prof) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := profileOverlay(t)
			split(t, o, "conversations") // movable alone, but the two belong together
			over, prof := sides(o, "brain")
			setup(t, o, over, prof)
			before := tree(t, o)
			note := build(t, o)
			if after := tree(t, o); after != before {
				t.Fatalf("changed:\n%s\nwas:\n%s", after, before)
			}
			if !strings.Contains(note, over) && !strings.Contains(note, prof) {
				t.Fatalf("note = %q", note)
			}
		})
	}
}

// The profile's app data directory being a link: T3 Code does not follow it, so nothing is made
// through it.
func TestBuildOverlayLinkedAppData(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	real := filepath.Join(o.Source, "real")
	mkdir(t, real)
	symlink(t, real, filepath.Join(o.Source, o.AppData))
	if note := build(t, o); !strings.Contains(note, filepath.Join(o.Source, o.AppData)) {
		t.Fatalf("note = %q", note)
	}
	if es, _ := os.ReadDir(real); len(es) != 0 {
		t.Fatalf("made %v through the link", es)
	}
}

// A profile that cannot be written does not keep agy from starting.
func TestBuildOverlayReadOnlyProfile(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	o := profileOverlay(t)
	split(t, o, "brain")
	src := filepath.Join(o.Source, o.AppData)
	if err := os.Chmod(src, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(src, 0o700) })
	before := tree(t, o)
	if note := build(t, o); note == "" || tree(t, o) != before {
		t.Fatalf("note = %q, tree:\n%s", note, tree(t, o))
	}
}

// A repaired overlay stays as it is, however its links are written, and agy running on it is no
// reason for a note.
func TestBuildOverlayAlreadyRepaired(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	over, prof := sides(o, "brain")
	write(t, filepath.Join(prof, "id", "work"), "x")
	symlink(t, prof, over)
	over, prof = sides(o, "conversations")
	mkdir(t, prof)
	if err := os.Chmod(prof, 0o750); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(filepath.Dir(over), prof)
	if err != nil {
		t.Fatal(err)
	}
	symlink(t, rel, over)
	startAgy(t, "agy", "", nil, "--gemini-dir", o.Path)
	before := tree(t, o)
	if note := build(t, o); note != "" || tree(t, o) != before {
		t.Fatalf("note = %q, tree:\n%s\nwas:\n%s", note, tree(t, o), before)
	}
}

// While an agy uses the overlay or the profile, a split overlay is left for a later start.
func TestBuildOverlayInUse(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(t *testing.T, o *Overlay) func(){
		"overlay by flag": func(t *testing.T, o *Overlay) func() {
			return startAgy(t, "agy", "", nil, "--gemini-dir", o.Path, "--app-data-dir", o.AppData)
		},
		"profile by flag": func(t *testing.T, o *Overlay) func() {
			return startAgy(t, "/opt/bin/agy", "", nil, "--gemini_dir="+o.Source)
		},
		"overlay by GEMINI_HOME": func(t *testing.T, o *Overlay) func() {
			return startAgy(t, "antigravity", "", []string{"GEMINI_HOME=" + o.Path})
		},
		"profile through a link": func(t *testing.T, o *Overlay) func() {
			alias := filepath.Join(t.TempDir(), "alias")
			symlink(t, o.Source, alias)
			return startAgy(t, "agy", "", []string{"GEMINI_HOME=" + alias})
		},
		"profile as ~/.gemini": func(t *testing.T, o *Overlay) func() {
			home := t.TempDir()
			symlink(t, o.Source, filepath.Join(home, ".gemini"))
			return startAgy(t, "agy", "", []string{"HOME=" + home})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := profileOverlay(t)
			split(t, o, "brain", "conversations")
			stop := start(t, o)
			before := tree(t, o)
			if note := build(t, o); !strings.Contains(note, "pid") {
				t.Fatalf("note = %q", note)
			}
			if after := tree(t, o); after != before {
				t.Fatalf("changed:\n%s\nwas:\n%s", after, before)
			}
			stop()
			if note := build(t, o); note != "" {
				t.Fatalf("after agy ended: note = %q", note)
			}
			wantShared(t, o, "brain")
			wantShared(t, o, "conversations")
		})
	}
}

// An agy on another directory, another program with the same flag, and another start of the shim
// do not hold a split overlay back.
func TestBuildOverlayNotInUse(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	split(t, o, "brain", "conversations")
	startAgy(t, "agy", "", []string{"HOME=" + t.TempDir()}, "--gemini-dir", t.TempDir())
	startAgy(t, "agy", "", []string{"HOME=" + t.TempDir()})
	startAgy(t, "agylike", "", nil, "--gemini-dir", o.Path)
	startAgy(t, "intelligence", "", nil, "client", "exec", "--", "/opt/bin/agy", "acp", "--gemini-dir", o.Source)
	if note := build(t, o); note != "" {
		t.Fatalf("note = %q", note)
	}
	wantShared(t, o, "brain")
	wantShared(t, o, "conversations")
}

// With an agy running, a directory on neither side is still made; only the split one waits.
func TestBuildOverlayInUseMakesMissing(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	split(t, o, "brain")
	startAgy(t, "agy", "", nil, "--gemini-dir", o.Path)
	if note := build(t, o); !strings.Contains(note, "pid") {
		t.Fatalf("note = %q", note)
	}
	wantShared(t, o, "conversations")
	over, prof := sides(o, "brain")
	if st, err := os.Lstat(over); err != nil || !st.IsDir() {
		t.Fatalf("brain: %v %v", st, err)
	}
	if _, err := os.Lstat(prof); !os.IsNotExist(err) {
		t.Fatalf("brain in the profile: %v", err)
	}
}

// An agy that already runs may make its directory between the two steps of makeState: the profile's
// side goes again, so the next start sees a split and not a conflict.
func TestMakeStateLosesToAgy(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	split(t, o, "brain")
	over, prof := sides(o, "brain")
	if err := makeState(stateDir{over: over, prof: prof}); err == nil {
		t.Fatal("no error")
	}
	if d, err := readStateDir(over, prof); err != nil || d.do != stateMove {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestAgyProcUses(t *testing.T) {
	t.Parallel()
	dir := realPath(t.TempDir())
	gem := filepath.Join(dir, "gemini")
	mkdir(t, gem, gem+"-other")
	for name, c := range map[string]struct {
		p    agyProc
		want bool
	}{
		"flag before env":     {agyProc{args: []string{"agy", "--gemini-dir", "/x"}, env: []string{"GEMINI_HOME=" + gem}}, false},
		"env before home":     {agyProc{args: []string{"agy"}, env: []string{"HOME=/x", "GEMINI_HOME=" + gem}}, true},
		"nothing known":       {agyProc{args: []string{"agy", "acp"}}, true},
		"relative, cwd known": {agyProc{args: []string{"agy", "--gemini-dir=gemini"}, cwd: dir}, true},
		"relative elsewhere":  {agyProc{args: []string{"agy", "--gemini-dir=gemini-other"}, cwd: dir}, false},
		"relative, no cwd":    {agyProc{args: []string{"agy", "--gemini-dir=other"}}, true},
		"open file":           {agyProc{args: []string{"agy"}, env: []string{"HOME=/x"}, open: []string{gem + "/a.db"}}, true},
		"works in it":         {agyProc{args: []string{"agy"}, env: []string{"HOME=/x"}, cwd: gem}, true},
		"similar name":        {agyProc{args: []string{"agy"}, env: []string{"HOME=/x"}, open: []string{gem + "-other/a.db"}}, false},
	} {
		if got := c.p.uses([]string{gem}); (got != "") != c.want {
			t.Errorf("%s: %q, want in use %v", name, got, c.want)
		}
	}
}

func TestParseProcArgs2(t *testing.T) {
	t.Parallel()
	raw := func(argc uint32, rest string) []byte {
		return append(binary.NativeEndian.AppendUint32(nil, argc), rest...)
	}
	args, env, ok := parseProcArgs2(raw(3, "/opt/agy\x00\x00\x00agy\x00\x00acp\x00HOME=/h\x00A=b\x00\x00ptr_munge=\x00"))
	if !ok || !slices.Equal(args, []string{"agy", "", "acp"}) || !slices.Equal(env, []string{"HOME=/h", "A=b"}) {
		t.Fatalf("%q %q %v", args, env, ok)
	}
	if args, env, ok := parseProcArgs2(raw(1, "/opt/agy\x00agy\x00")); !ok || len(args) != 1 || len(env) != 0 {
		t.Fatalf("no environment: %q %q %v", args, env, ok)
	}
	for _, bad := range [][]byte{nil, {1}, raw(0, "/a\x00a\x00"), raw(9, "/a\x00a\x00"), raw(1<<31, "/a\x00a\x00"), raw(1, "/a")} {
		if _, _, ok := parseProcArgs2(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// TestFakeShim is no test: TestClientExecRepairsOverlay runs it as `intelligence client exec`.
func TestFakeShim(t *testing.T) {
	agy := os.Getenv("CLIENTGW_FAKE_SHIM")
	if agy == "" {
		return
	}
	os.Exit(CLI(t.Context(), []string{"exec", "--", agy, "acp", "--gemini-dir", os.Getenv("CLIENTGW_PROFILE"), "--app-data-dir", "antigravity-acp"},
		os.Getenv, os.Stdout, os.Stderr, ok))
}

// The whole start, in processes of its own and several at once: agy starts, on a repaired overlay,
// or with the reason on stderr when there is a conflict.
func TestClientExecRepairsOverlay(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, conflict := range []bool{false, true} {
		home := t.TempDir()
		setUp(t, home, allThree, true)
		prof := filepath.Join(home, "profile")
		o := &Overlay{Source: prof, Path: filepath.Join(overlayRoot(home), overlayKey(prof), "gemini"), AppData: "antigravity-acp"}
		split(t, o, "brain", "conversations")
		if conflict {
			_, brain := sides(o, "brain")
			mkdir(t, brain)
		}
		agy := filepath.Join(home, "bin", "agy")
		write(t, agy, "#!/bin/sh\necho started \"$3\"\n")
		if err := os.Chmod(agy, 0o700); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				cmd := exec.Command(self, "-test.run=^TestFakeShim$")
				cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "CLIENTGW_FAKE_SHIM=" + agy, "CLIENTGW_PROFILE=" + prof}
				var errb strings.Builder
				cmd.Stderr = &errb
				out, err := cmd.Output()
				if err != nil || string(out) != "started "+o.Path+"\n" {
					t.Errorf("agy: %q %v %s", out, err, errb.String())
				}
				if conflict && !strings.Contains(errb.String(), "both ") {
					t.Errorf("stderr = %q", errb.String())
				}
			})
		}
		wg.Wait()
		if conflict {
			continue
		}
		// a start may have found another's agy running and left the work: one more, alone
		build(t, &Overlay{Source: o.Source, Path: o.Path, AppData: o.AppData, Roots: filepath.Join(home, "r.pem"), CA: CAPath(home)})
		wantShared(t, o, "brain")
		wantShared(t, o, "conversations")
	}
}

// Starts at the same moment: none fails, nothing is lost and every one ends on the same directories.
func TestBuildOverlayConcurrentStarts(t *testing.T) {
	t.Parallel()
	for name, names := range map[string][]string{"fresh": nil, "split": {"brain", "conversations"}, "one split": {"conversations"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 5 {
				o := profileOverlay(t)
				split(t, o, names...)
				var wg sync.WaitGroup
				begin := make(chan struct{})
				for i := range 8 {
					c := *o
					if names == nil && i%2 == 1 { // another home's overlay of the same profile
						c.Path = filepath.Join(filepath.Dir(o.Path), "other")
						c.Roots += ".other"
					}
					wg.Go(func() {
						<-begin
						if err := BuildOverlay(&c, testToken, time.Now()); err != nil || len(c.Notes) != 0 {
							t.Errorf("%v %q", err, c.Notes)
						}
					})
				}
				close(begin)
				wg.Wait()
				other := *o
				other.Path = filepath.Join(filepath.Dir(o.Path), "other")
				for _, n := range []string{"brain", "conversations"} {
					wantShared(t, o, n)
					if names == nil {
						wantShared(t, &other, n)
					}
				}
				for _, n := range names {
					_, prof := sides(o, n)
					if b, err := os.ReadFile(filepath.Join(prof, "id", "work")); err != nil || string(b) != n {
						t.Fatalf("%s: %q %v", n, b, err)
					}
				}
			}
		})
	}
}

// A lock that is never released holds a start up for a moment only, and a lock left by a dead
// process does not exist: flock ends with its holder.
func TestBuildOverlayLockHeld(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	split(t, o, "brain")
	f, err := os.Open(filepath.Join(o.Path, o.AppData))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	before := tree(t, o)
	if note := build(t, o); !strings.Contains(note, "another start") || tree(t, o) != before {
		t.Fatalf("note = %q", note)
	}
	_ = f.Close()
	if note := build(t, o); note != "" {
		t.Fatalf("note = %q", note)
	}
	wantShared(t, o, "brain")
}

// An overlay on another filesystem than the profile cannot change places with it in one step: it
// stays, with a note, and nothing is left behind in the profile.
func TestBuildOverlayOtherFilesystem(t *testing.T) {
	t.Parallel()
	o := profileOverlay(t)
	shm, err := os.MkdirTemp("/dev/shm", "clientgw-test-")
	if err != nil {
		t.Skipf("no second filesystem: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shm) })
	dev := func(p string) any {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.Sys().(*syscall.Stat_t).Dev
	}
	if dev(shm) == dev(o.Source) {
		t.Skip("one filesystem")
	}
	o.Path = filepath.Join(shm, "gemini")
	split(t, o, "brain", "conversations")
	before := tree(t, o)
	if note := build(t, o); note == "" || tree(t, o) != before {
		t.Fatalf("note = %q, tree:\n%s", note, tree(t, o))
	}
}

// Both ways agy is started hand on what the overlay left as it was.
func TestAgentRoutePassesOverlayNotes(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	setUp(t, home, allThree, true)
	gem := filepath.Join(home, "profile")
	write(t, filepath.Join(gem, agyDefaultAppData, "brain"), "a file")
	_, args, note, routed := AgentRoute(ok, time.Now)([]string{"HOME=" + home}, []string{"agy", "--gemini-dir", gem})
	if !routed || !strings.Contains(note, "brain") || slices.Contains(args, gem) {
		t.Fatalf("%v %q %q", routed, note, args)
	}
}
