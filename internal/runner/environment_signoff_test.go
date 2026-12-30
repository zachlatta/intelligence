package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/signoff"
)

// signedChange is what a checkpoint of the run's checkout has a sign-off show of the environment file.
func (g *landRig) signedChange() signoff.EnvironmentChange {
	g.t.Helper()
	m, err := WriteCheckpoint(g.t.Context(), g.env(), g.clone, "main", filepath.Join(g.t.TempDir(), "out"))
	if err != nil || m.Change == nil || m.Change.Environment == nil {
		g.t.Fatalf("%+v (%v)", m, err)
	}
	return *m.Change.Environment
}

// landsSetup lands sha, whose file passed its try and its checks, with what its sign-off showed.
func (g *landRig) landsSetup(sha, file, shown string) LandResult {
	g.t.Helper()
	return g.land(sha, "", func(o *LandOptions) {
		o.Environment, o.Signoff, o.Checked = EnvironmentFingerprint(file), shown, g.ownPassed(sha)
	})
}

func regularFile(source string) environmentVersion {
	return environmentVersion{mode: "100644", object: "a", source: source, readable: true}
}

// A sign-off shows what the run's commits do to the environment file, for they are what lands: a file put
// back or edited in the checkout and its index, and not committed, changes nothing of it.
func TestASignoffShowsWhatTheCommitsDoToTheSetup(t *testing.T) {
	t.Parallel()
	one, two := "version: 1\ncheck: make one\n", "version: 1\ncheck: make two\n"
	g := newLandRig(t, "")
	g.commit(g.clone, "work", map[string]string{"a.txt": "a\n"})
	if c := g.signedChange(); c.State != signoff.EnvironmentUnchanged || c.Diff != "" || c.From != noEnvironmentFile || c.To != noEnvironmentFile {
		t.Errorf("commits that leave it alone: %+v", c)
	}
	g.commit(g.clone, "add it", map[string]string{EnvironmentFile: one})
	if c := g.signedChange(); c.State != signoff.EnvironmentChanged || !c.Full || !strings.Contains(c.Diff, "--- /dev/null\n") || !strings.Contains(c.Diff, "+check: make one\n") ||
		c.From != noEnvironmentFile || c.To != EnvironmentFingerprint(one) {
		t.Errorf("the first file: %+v", c)
	}
	gitT(t, g.clone, "push", "-q", "origin", "HEAD:main")
	g.commit(g.clone, "change it", map[string]string{EnvironmentFile: two})
	g.write(g.clone, map[string]string{EnvironmentFile: one})
	gitT(t, g.clone, "add", EnvironmentFile)
	if c := g.signedChange(); c.State != signoff.EnvironmentChanged || !strings.Contains(c.Diff, "-check: make one\n+check: make two\n") ||
		c.From != EnvironmentFingerprint(one) || c.To != EnvironmentFingerprint(two) {
		t.Errorf("a commit whose file the checkout has otherwise: %+v", c)
	}
	gitT(t, g.clone, "commit", "-q", "-m", "put it back")
	g.write(g.clone, map[string]string{EnvironmentFile: two})
	if c := g.signedChange(); c.State != signoff.EnvironmentUnchanged {
		t.Errorf("commits that end where they began: %+v", c)
	}
	gitT(t, g.clone, "checkout", "-q", "--", EnvironmentFile)
	gitT(t, g.clone, "rm", "-q", EnvironmentFile)
	g.commit(g.clone, "remove it", nil)
	if c := g.signedChange(); c.State != signoff.EnvironmentChanged || !strings.Contains(c.Diff, "+++ /dev/null\n") || !strings.Contains(c.Diff, "-check: make one\n") || c.To != noEnvironmentFile {
		t.Errorf("a removal: %+v", c)
	}
}

// A land pushes a change of the environment file only when the sign-off showed that very change in full:
// from the version the base branch has to the one that lands. Where no person signs, none is needed.
func TestOnlyTheSetupTheSignoffShowedLands(t *testing.T) {
	t.Parallel()
	one, two, three := "version: 1\ncheck: 'true'\n", "version: 1\ncheck: test -f README.md\n", "version: 1\n"
	print1, print2, print3 := EnvironmentFingerprint(one), EnvironmentFingerprint(two), EnvironmentFingerprint(three)
	g := newLandRig(t, landGates)
	g.moveMain("a setup", map[string]string{EnvironmentFile: one})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	sha := g.commit(g.clone, "another", map[string]string{EnvironmentFile: two})
	before := g.remoteMain()
	for name, shown := range map[string]string{
		"nobody said":             "",
		"nothing, or not all":     signoffShowedNone,
		"another new version":     environmentStep(print1, print3),
		"it, over another base's": environmentStep(print3, print2),
		"it, as the first file":   environmentStep(noEnvironmentFile, print2),
	} {
		res := g.landsSetup(sha, two, shown)
		if res.Outcome != LandNotRun || res.Pushed || !strings.HasPrefix(res.Detail, BackToTheSignoff) || LandEvidenceProblem(res) != "" || g.remoteMain() != before {
			t.Errorf("shown %s: %+v", name, res)
		}
	}
	if res := g.landsSetup(sha, two, environmentStep(print1, print2)); res.Outcome != LandLanded || g.remoteMain() != sha {
		t.Fatalf("the change that was shown: %+v", res)
	}
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	gitT(t, g.clone, "rm", "-q", EnvironmentFile)
	gone := g.commit(g.clone, "remove it", nil)
	if res := g.land(gone, "", func(o *LandOptions) { o.Signoff = signoffShowedNone }); res.Outcome != LandNotRun || !strings.HasPrefix(res.Detail, BackToTheSignoff) || g.remoteMain() != sha {
		t.Errorf("a removal nobody was shown: %+v", res)
	}
	if res := g.land(gone, "", func(o *LandOptions) { o.Signoff = environmentStep(print2, noEnvironmentFile) }); res.Outcome != LandLanded {
		t.Errorf("a removal that was shown: %+v", res)
	}
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	last := g.commit(g.clone, "a last one", map[string]string{EnvironmentFile: three})
	if res := g.landsSetup(last, three, signoffNotNeeded); res.Outcome != LandLanded {
		t.Errorf("where no person signs: %+v", res)
	}
}

// What a land compares with the sign-off is the base branch as origin has it when it lands, whatever the
// checkout took for the base branch when the sign-off read the change.
func TestALandComparesTheSetupWithTheBaseBranchAsItIsNow(t *testing.T) {
	t.Parallel()
	file := "version: 1\ncheck: 'true'\n"
	g := newLandRig(t, landGates)
	before := g.remoteMain()
	sha := g.commit(g.clone, "a setup", map[string]string{EnvironmentFile: file})
	gitT(t, g.clone, "update-ref", "refs/remotes/origin/main", sha)
	c := g.signedChange()
	if c.State != signoff.EnvironmentUnchanged {
		t.Fatalf("the sign-off: %+v", c)
	}
	if res := g.landsSetup(sha, file, signoffShowedNone); res.Outcome != LandNotRun || !strings.HasPrefix(res.Detail, BackToTheSignoff) || g.remoteMain() != before {
		t.Fatalf("the land: %+v", res)
	}
	// Fetched by the land, the base branch is right again, and so is the next sign-off.
	if c = g.signedChange(); c.State != signoff.EnvironmentChanged || c.From != noEnvironmentFile {
		t.Fatalf("the next sign-off: %+v", c)
	}
	if res := g.landsSetup(sha, file, environmentStep(c.From, c.To)); res.Outcome != LandLanded {
		t.Fatalf("the land of what it showed: %+v", res)
	}
}

// The environment file is compared as text by Intelligence itself: no Git attribute, committed or the
// checkout's own, decides whether a sign-off shows its change.
func TestNoGitAttributeDecidesWhatASignoffShowsOfTheSetup(t *testing.T) {
	t.Parallel()
	const rule = EnvironmentFile + " -diff -text binary\n"
	for name, write := range map[string]func(g *landRig){
		"committed":      func(g *landRig) { g.commit(g.clone, "attributes", map[string]string{".gitattributes": rule}) },
		"the checkout's": func(g *landRig) { g.write(g.clone, map[string]string{".git/info/attributes": rule}) },
		"beside the file": func(g *landRig) {
			g.commit(g.clone, "attributes", map[string]string{".intelligence/.gitattributes": "* -diff\n"})
		},
		"by configuration": func(g *landRig) { gitT(g.t, g.clone, "config", "diff.external", "true") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, "")
			g.moveMain("a setup", map[string]string{EnvironmentFile: "version: 1\ncheck: make one\n"})
			gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
			write(g)
			g.commit(g.clone, "change it", map[string]string{EnvironmentFile: "version: 1\ncheck: make two\n"})
			if c := g.signedChange(); !c.Full || !strings.Contains(c.Diff, "-check: make one\n+check: make two\n") {
				t.Errorf("%+v", c)
			}
		})
	}
}

// An environment file holds no credential and no mark of a private key anywhere, its comments included. One
// that does is refused with its line, never its text, and a sign-off says that it was not read.
func TestTheSetupFileHoldsNoCredentialInItsComments(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]string{
		"a token":               "ghp_" + strings.Repeat("a", 36),
		"an API key":            "sk-" + strings.Repeat("b", 30),
		"one of Intelligence":   "igt_" + strings.Repeat("c", 43),
		"the start of a key":    "-----BEGIN RSA " + "PRIVATE KEY-----",
		"the end of a key":      "-----END " + "PRIVATE KEY-----",
		"a key of another kind": "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----",
	} {
		_, err := ParseEnvironment([]byte("version: 1\n# note\n# " + held + "\n"))
		if err == nil || !strings.Contains(err.Error(), "line 3 looks like a credential") || strings.Contains(err.Error(), held) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParseEnvironment([]byte("version: 1\n# the risk-assessment-of-the-production-database is elsewhere\n")); err != nil {
		t.Errorf("plain words: %v", err)
	}
	g := newLandRig(t, "")
	held := "ghp_" + strings.Repeat("d", 36)
	g.commit(g.clone, "a setup", map[string]string{EnvironmentFile: "version: 1\n# " + held + "\n"})
	if c := g.signedChange(); c.State != signoff.EnvironmentUnread || !strings.Contains(c.Reason, "line 2") || strings.Contains(c.Reason+c.Diff, held) {
		t.Errorf("at a sign-off: %+v", c)
	}
}

// Lines a change adds are shown as they are written. In a line it removes, what looks like a credential is
// taken out of that line, and nothing of the lines beside it.
func TestAddedSetupLinesAreShownWhole(t *testing.T) {
	t.Parallel()
	was := "version: 1\n# password: hunter2\n# -----BEGIN RSA " + "PRIVATE KEY-----\n# the line after it\n# -----END RSA " + "PRIVATE KEY-----\n# the last line\n"
	is := "version: 1\nenv: {APP_PASSWORD: local-only, API_TOKEN: \"token=abc\"}\n"
	diff, full := environmentDiff(regularFile(was), regularFile(is), maxEnvironmentDiff)
	if !full {
		t.Fatalf("not full:\n%s", diff)
	}
	for _, want := range []string{"+env: {APP_PASSWORD: local-only, API_TOKEN: \"token=abc\"}\n", "\n-# the line after it\n", "\n-# the last line\n", "\n-# password:"} {
		if !strings.Contains(diff, want) {
			t.Errorf("no %q in\n%s", want, diff)
		}
	}
	if strings.Contains(diff, "hunter2") {
		t.Errorf("a removed credential is shown:\n%s", diff)
	}
}

// Each kind of credential of Intelligence's own that a new file is refused for is taken out of a line a
// change removes, and only it. The lines the change adds beside it stay whole.
func TestRemovedSetupLinesShowNoCredential(t *testing.T) {
	t.Parallel()
	kinds := map[string]string{"pdw": "pdw_" + strings.Repeat("a", 16) + "_" + strings.Repeat("Z", 32)}
	for _, kind := range []string{"ibk", "ibak", "imcp", "iwfk", "isql", "irt", "igt"} {
		kinds[kind] = kind + "_" + strings.Repeat("Z", 43)
	}
	for kind, held := range kinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			if credentialLine("# "+held) != 1 {
				t.Fatal("a new file may hold it")
			}
			const added = "+# note: it moved to another place\n+env: {APP_PASSWORD: local-only}\n"
			diff, full := environmentDiff(regularFile("version: 1\n# before "+held+" after\n# the next line\n"),
				regularFile("version: 1\n"+strings.ReplaceAll(added, "+", "")), maxEnvironmentDiff)
			if !full || strings.Contains(diff, strings.Repeat("Z", 8)) || !strings.Contains(diff, "\n-# before ") || !strings.Contains(diff, "… after\n-# the next line\n") {
				t.Errorf("full %v:\n%s", full, diff)
			}
			if !strings.Contains(diff, added) {
				t.Errorf("the added lines are not whole:\n%s", diff)
			}
		})
	}
}

// A character that shows nothing, or turns the order of those beside it, is named where it stands.
func TestHiddenCharactersOfTheSetupAreNamed(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"plain, é 漢字 🌱\tand a tab": "plain, é 漢字 🌱\tand a tab",
		"a\u202eb\u202cc":          "a<U+202E>b<U+202C>c",
		"\u2066x\u2069":            "<U+2066>x<U+2069>",
		"\u200e\u200f\u061c":       "<U+200E><U+200F><U+061C>",
		"no\u200bthing\u200d":      "no<U+200B>thing<U+200D>",
		"\ufeffversion":            "<U+FEFF>version",
		"soft\u00adhyphen":         "soft<U+00AD>hyphen",
		"the end\r":                "the end<U+000D>",
		"\x00\x1b[2K":              "<U+0000><U+001B>[2K",
		"a\u00a0b\u2028":           "a<U+00A0>b<U+2028>",
		"\u3164\ufe0f":             "<U+3164><U+FE0F>",
		"\u2065\ufff0\U000e0080":   "<U+2065><U+FFF0><U+E0080>",
		"bad \xff byte":            "bad <0xFF> byte",
	} {
		if got := visibleText(in); got != want {
			t.Errorf("%q shows as %q, want %q", in, got, want)
		}
	}
	diff, _ := environmentDiff(regularFile("version: 1\n"), regularFile("version: 1\ncheck: make \u202etset\n"), maxEnvironmentDiff)
	if !strings.Contains(diff, "+check: make <U+202E>tset\n") {
		t.Errorf("in a diff:\n%s", diff)
	}
}

// A diff has the changed lines with three beside them, and says where they are.
func TestTheSetupsDiffIsAUnifiedOne(t *testing.T) {
	t.Parallel()
	const name = "--- a/" + EnvironmentFile + "\n+++ b/" + EnvironmentFile + "\n"
	for what, tt := range map[string]struct{ was, is, want string }{
		"in the middle and at the end": {"1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", "1\n2\n3\n4\nfive\n6\n7\n8\n9\n10\n11\n",
			"@@ -2,9 +2,10 @@\n 2\n 3\n 4\n-5\n+five\n 6\n 7\n 8\n 9\n 10\n+11\n"},
		"far apart": {"a\n1\n2\n3\n4\n5\n6\n7\n8\nb\n", "A\n1\n2\n3\n4\n5\n6\n7\n8\nB\n",
			"@@ -1,4 +1,4 @@\n-a\n+A\n 1\n 2\n 3\n@@ -7,4 +7,4 @@\n 6\n 7\n 8\n-b\n+B\n"},
		"the last line break": {"a", "a\n", "@@ -1,1 +1,1 @@\n-a\n\\ No newline at end of file\n+a\n"},
		"from nothing":        {"", "a\n", "@@ -0,0 +1,1 @@\n+a\n"},
	} {
		if got, full := environmentDiff(regularFile(tt.was), regularFile(tt.is), maxEnvironmentDiff); !full || got != name+tt.want {
			t.Errorf("%s:\n%s\nwant\n%s", what, got, name+tt.want)
		}
	}
}

// A file of the largest size put in the place of another of that size is shown whole. A change that is too
// large to show is left out, and what stands in its place says so and counts as not shown.
func TestASetupIsShownWholeOrSaidNotToBe(t *testing.T) {
	t.Parallel()
	was, is := strings.Repeat("a\n", maxEnvironmentFile/2), strings.Repeat("b\n", maxEnvironmentFile/2)
	diff, full := environmentDiff(regularFile(was), regularFile(is), maxEnvironmentDiff)
	if !full || strings.Count(diff, "\n+b") != maxEnvironmentFile/2 || strings.Count(diff, "\n-a") != maxEnvironmentFile/2 {
		t.Errorf("the largest file: full %v, %d bytes", full, len(diff))
	}
	diff, full = environmentDiff(regularFile(was), regularFile(is), 1000)
	if full || diff != tooLargeToShow() || !strings.HasPrefix(diff, notShownInFull) {
		t.Errorf("too large: full %v, %d bytes: %.80s", full, len(diff), diff)
	}
}

// What the commits themselves hold and nobody can be shown is said with what to do about it, and marked as
// only other commits' to put right. What Intelligence could not read is not.
func TestASetupThatCannotBeShownSaysWhatToFix(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ file, says string }{
		"too large":    {"version: 1\n" + strings.Repeat("#\n", maxEnvironmentFile/2), "at most 64 KiB: commit it as one"},
		"a credential": {"version: 1\n# ghp_" + strings.Repeat("e", 36) + "\n", "line 2 of it"},
		"a link":       {"", "not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, "")
			if tt.file == "" {
				g.linkSetup(g.clone)
			} else {
				g.commit(g.clone, "a setup", map[string]string{EnvironmentFile: tt.file})
			}
			if c := g.signedChange(); c.State != signoff.EnvironmentUnread || !c.Fix || !strings.Contains(c.Reason, tt.says) || c.Diff != "" {
				t.Errorf("%+v", c)
			}
		})
	}
	g := newLandRig(t, "")
	head := gitT(t, g.clone, "rev-parse", "HEAD")
	if c := readEnvironmentChange(t.Context(), g.env(), g.clone, strings.Repeat("0", 40), head); c.State != signoff.EnvironmentUnread || c.Fix || c.Reason == "" {
		t.Errorf("a base commit that is not there: %+v", c)
	}
}

// linkSetup commits a symbolic link where the environment file goes.
func (g *landRig) linkSetup(dir string) string {
	g.t.Helper()
	at := filepath.Join(dir, EnvironmentFile)
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", at); err != nil {
		g.t.Fatal(err)
	}
	return g.commit(dir, "a link", nil)
}

// A file on the base branch that no run can use can be put right: a sign-off names it as one that cannot be
// shown, and shows all of the file that takes its place, or that it goes. What it showed lands.
func TestAnUnusableSetupOnTheBaseBranchCanBePutRight(t *testing.T) {
	t.Parallel()
	const file = "version: 1\ncheck: 'true'\n"
	for name, spoil := range map[string]func(g *landRig){
		"a link": func(g *landRig) {
			g.linkSetup(g.other)
			gitT(g.t, g.other, "push", "-q", "origin", "HEAD:main")
		},
		"too large": func(g *landRig) {
			g.moveMain("too large", map[string]string{EnvironmentFile: strings.Repeat("#\n", maxEnvironmentFile)})
		},
	} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, removed %v", name, removed), func(t *testing.T) {
				t.Parallel()
				g := newLandRig(t, landGates)
				spoil(g)
				gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
				gitT(t, g.clone, "rm", "-q", EnvironmentFile)
				files, tried, want := map[string]string(nil), "", noEnvironmentFile
				if !removed {
					files, tried, want = map[string]string{EnvironmentFile: file}, EnvironmentFingerprint(file), EnvironmentFingerprint(file)
				}
				sha := g.commit(g.clone, "put it right", files)
				c := g.signedChange()
				if c.State != signoff.EnvironmentChanged || !c.Full || c.To != want || strings.Count(c.Diff, "The version before this change cannot be shown") != 1 ||
					strings.Contains(c.Diff, "+version: 1\n+check: 'true'\n") == removed {
					t.Fatalf("the sign-off: %+v", c)
				}
				res := g.land(sha, "", func(o *LandOptions) {
					o.Environment, o.Signoff, o.Checked = tried, environmentStep(c.From, c.To), g.ownPassed(sha)
				})
				if res.Outcome != LandLanded || g.remoteMain() != sha {
					t.Errorf("the land: %+v", res)
				}
			})
		}
	}
}

// A checkpoint is the run's backup: a change of the environment file that grows too large to send, two of
// the largest files made of characters that are each named when shown, is left out of it and said to be,
// and the checkpoint is whole. The host holds any runner's answer to the same bound.
func TestALargeSetupChangeNeverCostsTheCheckpoint(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "")
	g.moveMain("one", map[string]string{EnvironmentFile: strings.Repeat("\u202e", maxEnvironmentFile/len("\u202e"))})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	head := g.commit(g.clone, "another", map[string]string{EnvironmentFile: strings.Repeat("\x01", maxEnvironmentFile)})
	out := filepath.Join(t.TempDir(), "out")
	if _, err := WriteCheckpoint(t.Context(), g.env(), g.clone, "main", out); err != nil {
		t.Fatal(err)
	}
	m, err := ReadMeta(out) // as the host does
	if err != nil || m.Head != head || m.Bundle == nil || m.Change == nil {
		t.Fatalf("the checkpoint: %+v (%v)", m, err)
	}
	if c := m.Change.Environment; c == nil || c.State != signoff.EnvironmentChanged || c.Full || c.Diff != tooLargeToShow() || c.To == "" {
		t.Errorf("the change of the file: %+v", c)
	}
	if n := jsonSize(m); n > 4<<20 {
		t.Errorf("the checkpoint is %d bytes as JSON", n)
	}

	// '<' is six bytes in JSON: text within its bound can still be too long to send.
	if diff, full := environmentDiff(regularFile(""), regularFile(strings.Repeat("<", maxEnvironmentDiff-200)), maxEnvironmentDiff); full || diff != tooLargeToShow() {
		t.Errorf("text that grows as JSON: full %v, %d bytes", full, len(diff))
	}
	small := &signoff.EnvironmentChange{State: signoff.EnvironmentChanged, Diff: "+a\n", Full: true}
	if fitEnvironment(nil) != nil || fitEnvironment(small) != small {
		t.Error("the host changes what fits")
	}
	if c := fitEnvironment(&signoff.EnvironmentChange{State: signoff.EnvironmentChanged, Diff: strings.Repeat("a", 2*maxEnvironmentJSON), Full: true}); c.Full || c.Diff != tooLargeToShow() {
		t.Errorf("the host takes %d bytes, full %v", len(c.Diff), c.Full)
	}
	if c := fitEnvironment(&signoff.EnvironmentChange{State: signoff.EnvironmentUnread, Reason: strings.Repeat("a", 2*maxEnvironmentJSON)}); c.State != signoff.EnvironmentUnread || len(c.Reason) > 200 {
		t.Errorf("the host takes a reason of %d bytes", len(c.Reason))
	}
}

// Which environment file the base branch has is asked of the run's own repository, as the host names it: the
// remotes and the Git configuration of the run's checkout do not answer for it.
func TestTheBaseBranchsSetupIsReadFromTheRunsRepository(t *testing.T) {
	t.Parallel()
	file := "version: 1\ncheck: test -f README.md\n"
	g := newTryRig(t, map[string]string{EnvironmentFile: file})
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "clone", "-q", g.bare, other)
	writeFiles(t, other, map[string]string{EnvironmentFile: "version: 1\n"})
	gitT(t, other, "commit", "-q", "-a", "-m", "another file")
	gitT(t, g.work, "remote", "set-url", "origin", other)
	gitT(t, g.work, "config", "url."+other+".insteadOf", "file://"+g.bare)
	c, err := g.m.readSetupChange(t.Context(), g.m.get(startRun), gitT(t, g.work, "rev-parse", "HEAD"), true, nil, nil)
	if err != nil || c.BaseFile != EnvironmentFingerprint(file) {
		t.Fatalf("%+v (%v)", c, err)
	}
}

// Beside the file's own change a sign-off names the scripts its setup runs that the commits change.
func TestASignoffNamesTheSetupScriptsTheCommitsChange(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "")
	g.moveMain("a setup", map[string]string{EnvironmentFile: "version: 1\nsetup: [\"sh ./tools/setup.sh --fast\", npm ci]\n", "tools/setup.sh": "true\n", "tools/other.sh": "true\n"})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	g.commit(g.clone, "scripts", map[string]string{"tools/setup.sh": "make\n", "tools/other.sh": "make\n", AgentsSetup: "make\n"})
	if c := g.signedChange(); c.State != signoff.EnvironmentUnchanged || !slices.Equal(c.Scripts, []string{"tools/setup.sh"}) {
		t.Errorf("named by the setup: %+v", c)
	}
	g.commit(g.clone, "no setup key", map[string]string{EnvironmentFile: "version: 1\n"})
	if c := g.signedChange(); c.State != signoff.EnvironmentChanged || !slices.Equal(c.Scripts, []string{AgentsSetup}) {
		t.Errorf("the setup of a file that names none: %+v", c)
	}
}

// A gate needs the base branch only to say what a commit does to the environment file: a commit without the
// file is checked as ever in a checkout that has no ref of its base branch.
func TestAGateNeedsNoBaseBranchForACommitWithoutASetup(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{GatesFile: "checks:\n  - {name: app, run: test -f README.md}\n"})
	sha := g.commit(t, map[string]string{"a.txt": "a\n"})
	gitT(t, g.work, "update-ref", "-d", "refs/remotes/origin/main")
	if res := g.gate(t, ownCmd1, sha); !res.Passed() || outcomes(res.Checks) != "app:pass" {
		t.Fatalf("the gate: %+v", res)
	}
	with := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n"})
	if res, err := g.m.Gate(t.Context(), startRun, ownCmd2, with, nil, nil); err == nil {
		t.Errorf("a commit with the file, and nothing to compare it with: %+v", res)
	}
}

// The name of the outcome that says a setup failed is Intelligence's: no check of a repository has it.
func TestTheSetupsOutcomeHasANameOfItsOwn(t *testing.T) {
	t.Parallel()
	if _, err := ParseGates([]byte("checks:\n  - {name: " + setUpCheck + ", run: 'true'}\n")); err == nil || !strings.Contains(err.Error(), "Intelligence's own") {
		t.Errorf("%v", err)
	}
	if _, err := ParseGates([]byte("checks:\n  - {name: environment, run: 'true'}\n")); err != nil {
		t.Errorf("another name: %v", err)
	}
}

// Where a person signs, a land of a changed file starts no checks and pushes nothing until the sign-off has
// shown that change; and then every check runs in the setup the commit brings.
func TestALandOfAChangedSetupWaitsForItsSignoff(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	sha := g.commit(t, map[string]string{EnvironmentFile: ownFile("new"), GatesFile: needsOwn("new")})
	g.passTry(t, sha)
	show := func(shown map[string]any) {
		g.srv.mu.Lock()
		g.srv.shown = shown
		g.srv.mu.Unlock()
	}
	before := g.main(t)
	show(map[string]any{"needed": true})
	if l := g.land(t, 1, sha, sha); l.Outcome != LandNotRun || !strings.Contains(l.Detail, BackToTheSignoff) || g.main(t) != before || len(g.eng.commands("checks")) != 0 {
		t.Fatalf("not shown: %+v", l)
	}
	show(map[string]any{"needed": true, "from": noEnvironmentFile, "to": EnvironmentFingerprint(ownFile("new"))})
	if l := g.land(t, 2, sha, sha); l.Outcome != LandLanded || !l.Rechecked || checkResults(l) != "app:pass,public:pass" || g.main(t) != sha {
		t.Fatalf("shown: %+v", l)
	}
}

// The checks of a repair run that go on beside its logins have the environment that passed a try only when it
// is the base branch's: any other file's services never start there, nor does its setup run.
func TestARepairRunsOwnContainerRunsOnlyTheBaseBranchsSetup(t *testing.T) {
	t.Parallel()
	for name, base := range map[string]string{"another file": EnvironmentFingerprint("version: 1\n"), "none": noEnvironmentFile} {
		for _, kind := range []string{attemptKindGate, attemptKindVerify} {
			t.Run(name+" at a "+kind, func(t *testing.T) {
				t.Parallel()
				h := newRepairHost(t)
				h.eng.baseFile = base
				// The checks here fail without an environment.
				if err := runChecks(t.Context(), h.m, kind, attemptTestCmd1); err == nil || !strings.Contains(err.Error(), "no environment") {
					t.Errorf("the checks had one: %v", err)
				}
				if got := h.eng.events(); len(got) != 0 || h.eng.up() {
					t.Errorf("services %v", got)
				}
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.booked != h.freed {
					t.Errorf("booked %d times, given back %d", h.booked, h.freed)
				}
			})
		}
	}
}
