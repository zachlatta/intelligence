package preflight

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Synthetic ids and names: no real run, repository or host is in this file.
const (
	sampleRunID      = "a1b2c3d4-e5f6-4a0b-8c9d-0e1f2a3b4c5d"
	sampleProposalID = "b2c3d4e5-f6a7-4b1c-9d0e-1f2a3b4c5d6e"
	sampleSessionID  = "c3d4e5f6-a7b8-4c2d-8e1f-2a3b4c5d6e7f"
)

func fleetOpts(r *repo) Options {
	o := r.opts()
	o.Hosts = []string{"host-b"}
	o.Repos = []string{"example-org/example-private"}
	o.IDs = []string{"run " + sampleRunID, "proposal " + sampleProposalID, "session " + sampleSessionID}
	return o
}

func hookMsg(t *testing.T, o Options, msg string) []Result {
	t.Helper()
	file := filepath.Join(t.TempDir(), "COMMIT_EDITMSG")
	if err := os.WriteFile(file, []byte(msg), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Hook(context.Background(), o, HookCommitMsg, file)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A commit message that names a run, proposal or session by any prefix of its id (8 hex digits
// or more, with or without dashes, inside a branch or worktree name too) is refused, and the fix
// says what to write instead.
func TestHookRefusesRecentIDsByPrefix(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r)
	for _, c := range []struct{ msg, reason, fix string }{
		{"Fix the gate for run a1b2c3d4\n", `run id "a1b2c3d4"`, `"a run"`},
		{"Seen in wf-factory-task-a1b2c3d4e5f6\n", `run id "a1b2c3d4e5f6"`, `"a run"`},
		{"Answer proposal " + sampleProposalID + "\n", "proposal id", `"a proposal"`},
		{"From session C3D4E5F6-A7B8\n", "session id", `"a session"`},
	} {
		p := wantProblem(t, hookMsg(t, o, c.msg), CheckPrivate, "commit message:1", c.reason)
		if !strings.Contains(p.Fix, c.fix) {
			t.Errorf("%q: fix %q lacks %s", c.msg, p.Fix, c.fix)
		}
	}
	// fewer than 8 digits, another id, or a longer hex word that only starts the same: no problem
	for _, msg := range []string{"Bump to a1b2c3d\n", "Revert 0123456789ab\n", "x" + "a1b2c3d4 is part of a word\n"} {
		wantOK(t, hookMsg(t, o, msg), CheckPrivate)
	}
}

// A private repository's name, by owner/name or name alone, and a fleet host's name are refused
// with what to write instead.
func TestHookRefusesPrivateRepoAndHostNames(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r)
	p := wantProblem(t, hookMsg(t, o, "Port the job from example-private\n"), CheckPrivate, "commit message:1", `private repository "example-private"`)
	if !strings.Contains(p.Fix, `"a private repo"`) {
		t.Errorf("fix %q lacks \"a private repo\"", p.Fix)
	}
	wantProblem(t, hookMsg(t, o, "See example-org/example-private#3\n"), CheckPrivate, "commit message:1", "private repository")
	p = wantProblem(t, hookMsg(t, o, "Deployed from HOST-B today\n"), CheckPrivate, "commit message:1", `host "HOST-B"`)
	if !strings.Contains(p.Fix, `"a host"`) {
		t.Errorf("fix %q lacks \"a host\"", p.Fix)
	}
	wantOK(t, hookMsg(t, o, "Make example-private-ish names fine\n"), CheckPrivate)
}

// A date and time from the last 30 days in a commit message or a comment is a production
// timestamp; an old or made-up one, and one in test data (not a comment), is not.
func TestHookRefusesRecentProductionTimestamps(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r) // now is the fixture's, late in November 2026
	for _, msg := range []string{
		"The gate failed at 2026-11-28T09:15:02Z\n",
		"Seen 2026-11-20 14:05 UTC in production\n",
	} {
		p := wantProblem(t, hookMsg(t, o, msg), CheckPrivate, "commit message:1", "timestamp")
		if !strings.Contains(p.Fix, "2024-01-02T03:04:05Z") {
			t.Errorf("fix %q lacks a made-up time to use", p.Fix)
		}
	}
	for _, msg := range []string{"Use 2024-01-02T03:04:05Z in tests\n", "Ship it 2026-11-28\n", "Migration 20261128T0915\n", "Far off 2027-03-01T00:00:00Z\n"} {
		wantOK(t, hookMsg(t, o, msg), CheckPrivate)
	}

	r.write("internal/x/x_test.go", "package x\n\n// Copied from the 2026-11-27 08:00 UTC run\nvar at = \"2026-11-27T08:00:00Z\"\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), o, HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, res, CheckPrivate, "internal/x/x_test.go:3", "timestamp")
	for _, p := range check(t, res, CheckPrivate).Problems {
		if p.Where == "internal/x/x_test.go:4" {
			t.Errorf("test data flagged as a production timestamp: %+v", p)
		}
	}
}

// A staged line that names a run id or a private repository is refused before it enters history.
func TestPreCommitRefusesIDsAndRepos(t *testing.T) {
	r := newRepo(t)
	r.write("internal/x/x_test.go", "package x\n\n// Reproduces run "+sampleRunID[:8]+" in example-private\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), fleetOpts(r), HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, res, CheckPrivate, "internal/x/x_test.go:3", "run id")
	wantProblem(t, res, CheckPrivate, "internal/x/x_test.go:3", "private repository")
}

// The host's commit hooks in another public repository check only these fleet strings, not this
// repository's own hygiene rules (NoHygiene), which other repositories do not follow.
func TestNoHygieneChecksOnlyFleetStrings(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r)
	o.NoHygiene = true
	wantOK(t, hookMsg(t, o, "Reach it at "+privateIP+" from "+homeLeak+"\n"), CheckPrivate)
	wantProblem(t, hookMsg(t, o, "Run a1b2c3d4 on "+privateIP+"\n"), CheckPrivate, "commit message:1", "run id")
	r.write("data/x.csv", "a,b\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), o, HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantOK(t, res, CheckPrivate)
}

// make preflight finds them in outgoing commits too: the second layer before the gate.
func TestRunFindsIDsInOutgoingCommits(t *testing.T) {
	r := newRepo(t)
	r.write("README.md", "# fixture\n\nFixed in example-private.\n")
	r.commit("Follow up on run a1b2c3d4")
	res := run(t, fleetOpts(r))
	wantProblem(t, res, CheckPrivate, "commit message:1", "run id")
	wantProblem(t, res, CheckPrivate, "README.md:3", "private repository")
}

// LoadPrivate reads what the host client writes under ~/.config/intelligence, so a host that has
// connected needs no setup, plus this host's name and a person's own private strings.
func TestLoadPrivateReadsTheHostClientsFiles(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, FleetHostsFile), []byte("# hosts\nhost-b\nab\nlocalhost\n"), 0o600)
	os.WriteFile(filepath.Join(dir, PrivateReposFile), []byte("# repos\nexample-org/example-private\n"), 0o600)
	os.WriteFile(filepath.Join(dir, RecentIDsFile), []byte("# ids\nrun "+sampleRunID+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, SecretNamesFile), []byte("# secrets\nbilling/API_KEY\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "private-strings"), []byte("xy\n"), 0o600)
	env := map[string]string{"HOME": home}
	var o Options
	o.LoadPrivate(func(k string) string { return env[k] }, func() (string, error) { return "host-a.local", nil })
	if want := []string{"host-a", "host-b"}; !slices.Equal(o.Hosts, want) {
		t.Errorf("hosts = %q, want %q", o.Hosts, want)
	}
	if want := []string{"example-org/example-private"}; !slices.Equal(o.Repos, want) {
		t.Errorf("repos = %q, want %q", o.Repos, want)
	}
	if want := []string{"run " + sampleRunID}; !slices.Equal(o.IDs, want) {
		t.Errorf("ids = %q, want %q", o.IDs, want)
	}
	if want := []string{"billing/API_KEY"}; !slices.Equal(o.Secrets, want) {
		t.Errorf("secrets = %q, want %q", o.Secrets, want)
	}
	if want := []string{"xy"}; !slices.Equal(o.Private, want) {
		t.Errorf("private = %q, want %q", o.Private, want)
	}
}

// A private repository's bare name that the public repository already publishes (an ordinary word,
// or a public repository sharing a private fork's name) is not refused: editing a line that holds
// it would otherwise fail every time. Its owner/name, and a bare name the repository does not
// already hold, still are.
func TestPublishedBareRepoNameIsNotRefused(t *testing.T) {
	r := newRepo(t)
	r.write("docs/widgets.md", "# Widgets\n\nThe widgets page lists them.\n")
	r.commit("widgets docs")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	o := fleetOpts(r)
	o.Repos = append(o.Repos, "example-org/widgets")

	// commit-msg and pre-commit
	wantOK(t, hookMsg(t, o, "Rename the widgets page\n"), CheckPrivate)
	wantProblem(t, hookMsg(t, o, "Port example-org/widgets here\n"), CheckPrivate, "commit message:1", "private repository")
	wantProblem(t, hookMsg(t, o, "Port example-private here\n"), CheckPrivate, "commit message:1", "private repository")
	r.write("docs/widgets.md", "# Widgets\n\nThe widgets page lists all of them.\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), o, HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantOK(t, res, CheckPrivate)

	// make preflight on the outgoing commit
	r.commit("Reword the widgets page")
	wantOK(t, run(t, o), CheckPrivate)
	r.write("docs/widgets.md", "# Widgets\n\nThe widgets page lists all of them, as in example-private.\n")
	r.commit("Compare")
	wantProblem(t, run(t, o), CheckPrivate, "docs/widgets.md:3", "private repository")
}

// git's own merge subject names the branches merged, and a workflow branch holds its run's id:
// merging main into it is not refused, by commit-msg or preflight. A run id written in the merge's
// body, or in an ordinary message, still is.
func TestGitMergeSubjectNamingAWorkflowBranchIsNotRefused(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r)
	branch := "wf-factory-task-" + strings.ReplaceAll(sampleRunID, "-", "")[:12]
	for _, msg := range []string{
		"Merge branch 'main' into " + branch + "\n",
		"Merge remote-tracking branch 'origin/main' into " + branch + "\n",
		"Merge branch '" + branch + "'\n",
	} {
		wantOK(t, hookMsg(t, o, msg), CheckPrivate)
	}
	wantProblem(t, hookMsg(t, o, "Merge branch 'main' into "+branch+"\n\nAlso for run a1b2c3d4\n"), CheckPrivate, "commit message:3", "run id")
	wantProblem(t, hookMsg(t, o, "Work on "+branch+"\n"), CheckPrivate, "commit message:1", "run id")
	wantProblem(t, hookMsg(t, o, "Merge branch 'main' of example-private into "+branch+"\n"), CheckPrivate, "commit message:1", "private repository")

	// a real merge, checked by make preflight
	r.git("checkout", "-q", "-b", branch)
	r.write("internal/x/x.go", "package x\n")
	r.commit("Add x")
	r.git("checkout", "-q", "main")
	r.write("README.md", "# fixture\n\nmore\n")
	r.commit("main moves")
	r.git("checkout", "-q", branch)
	r.git("merge", "-q", "--no-edit", "main")
	if subject := r.git("log", "-1", "--format=%s"); !strings.Contains(subject, branch) {
		t.Fatalf("merge subject %q does not name the branch", subject)
	}
	wantOK(t, run(t, o), CheckPrivate)
}

func TestHookIgnoresGitHubRepositoriesInSecretNames(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r)
	secrets := []string{"billing/API_KEY", "github.com/TOKEN", "github.com/example-org/widgets/TOKEN",
		"other.example/org/repo", "github.com/-org/repo", "github.com/org/..", "github.com/org/repo.git"}
	o.Secrets = append(secrets, "github.com/example-org/widgets", "github.com/example-org/example-private")
	r.write("main.go", "package main\n\nimport \"github.com/example-org/widgets/internal/app\"\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), o, HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantOK(t, res, CheckPrivate)
	wantProblem(t, hookMsg(t, o, "See github.com/example-org/example-private/pkg"), CheckPrivate,
		"commit message:1", `private repository "example-org/example-private"`)
	for _, name := range secrets {
		wantProblem(t, hookMsg(t, o, name), CheckPrivate, "commit message:1", `secret name "`+name+`"`)
	}
}

// A name in the account's secret catalog (a --secret ask's or a secret slot's, such as a
// group/NAME pair) is refused, never its value, which no one here has: a group/NAME pair always,
// a bare name unless the published repository already holds it. A name with spaces is prose.
func TestHookRefusesSecretCatalogNames(t *testing.T) {
	r := newRepo(t)
	r.write("docs/keys.md", "# Keys\n\nSet API_KEY first.\n")
	r.commit("keys docs")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	o := fleetOpts(r)
	o.Secrets = []string{"billing/API_KEY", "LEDGER_TOKEN", "API_KEY", "Stripe key", "ab"}
	for msg, reason := range map[string]string{
		"Read billing/API_KEY from the broker\n": `secret name "billing/API_KEY"`,
		"Fetch BILLING/api_key\n":                `secret name "BILLING/api_key"`,
		"Pass ledger_token to the job\n":         `secret name "ledger_token"`,
	} {
		p := wantProblem(t, hookMsg(t, o, msg), CheckPrivate, "commit message:1", reason)
		if !strings.Contains(p.Fix, `"a secret"`) {
			t.Errorf("%q: fix %q lacks \"a secret\"", msg, p.Fix)
		}
	}
	for _, msg := range []string{"Set API_KEY in the test\n", "Rotate the Stripe key\n", "ab cd\n", "Use LEDGER_TOKENS\n"} {
		wantOK(t, hookMsg(t, o, msg), CheckPrivate)
	}
	r.write("internal/x/x_test.go", "package x\n\nvar name = \"billing/API_KEY\"\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), o, HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, res, CheckPrivate, "internal/x/x_test.go:3", "secret name")
}

// A hyphenated host's first label is a host name too: for quokka-dev, quokka as a word and
// quokka- prefixes (quokka-hash) are refused, unless the published repository already holds
// quokka as a word. A stem too short or generic to be anyone's is not.
func TestHookRefusesHostNameStems(t *testing.T) {
	r := newRepo(t)
	o := fleetOpts(r)
	o.Hosts = []string{"quokka-dev", "ab-dev", "ubuntu-box"}
	for _, msg := range []string{"Deployed on quokka today\n", "Name it quokka-hash\n", "Seen on QUOKKA-ci\n"} {
		p := wantProblem(t, hookMsg(t, o, msg), CheckPrivate, "commit message:1", `host "`)
		if !strings.Contains(p.Fix, `"a host"`) {
			t.Errorf("%q: fix %q lacks \"a host\"", msg, p.Fix)
		}
	}
	// the host itself is one problem, not one for it and one for its stem
	if ps := check(t, hookMsg(t, o, "Deployed on quokka-dev\n"), CheckPrivate).Problems; len(ps) != 1 {
		t.Errorf("quokka-dev: %d problems, want 1: %+v", len(ps), ps)
	}
	for _, msg := range []string{"Quokkas are fine\n", "ab cd\n", "Run it on ubuntu\n", "A not-quokka name\n"} {
		wantOK(t, hookMsg(t, o, msg), CheckPrivate)
	}

	// a stem the published repository already holds is an ordinary word there; the host is not
	r.write("docs/animals.md", "# Animals\n\nThe quokka smiles.\n")
	r.commit("animals")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	wantOK(t, hookMsg(t, o, "Draw a quokka\n"), CheckPrivate)
	wantOK(t, hookMsg(t, o, "Name it quokka-hash\n"), CheckPrivate)
	wantProblem(t, hookMsg(t, o, "Deployed on quokka-dev\n"), CheckPrivate, "commit message:1", `host "quokka-dev"`)
}

// A private repository's bare name that the published repository holds as an ordinary word is
// still refused where it is used as a reference to the repository: followed by a path, a section
// mark or a number, joined to a path, or in backticks.
func TestPublishedRepoNameUsedAsAReferenceIsRefused(t *testing.T) {
	r := newRepo(t)
	r.write("docs/widgets.md", "# Widgets\n\nThe widgets page lists them.\n")
	r.commit("widgets docs")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	o := fleetOpts(r)
	o.Repos = append(o.Repos, "example-org/widgets")
	for _, msg := range []string{
		"As in widgets work/2024-01-02-x/notes.md\n",
		"See widgets 03 §3\n",
		"Per Widgets §2\n",
		"From widgets/docs/plan.md\n",
		"Ported from `widgets`\n",
		"Ported from `widgets docs/x.md`\n",
		"See widgets 3.2 for why\n",
	} {
		p := wantProblem(t, hookMsg(t, o, msg), CheckPrivate, "commit message:1", "private repository")
		if !strings.Contains(p.Fix, `"a private repo"`) {
			t.Errorf("%q: fix %q lacks \"a private repo\"", msg, p.Fix)
		}
	}
	for _, msg := range []string{"Rename the widgets page\n", "Show 3 widgets\n", "The widgets, 3 of them\n", "Widgets and/or gadgets\n"} {
		wantOK(t, hookMsg(t, o, msg), CheckPrivate)
	}
	r.write("docs/widgets.md", "# Widgets\n\nThe widgets page lists them (widgets 03 §3).\n")
	r.git("add", ".")
	res, err := Hook(context.Background(), o, HookPreCommit, "")
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, res, CheckPrivate, "docs/widgets.md:3", "private repository")
}

// A 3-letter stem is a host name too (fox of fox-dev), and a stem found only inside a binary file
// (bytes of a compressed image) is not published as a word.
func TestHookRefusesShortHostStemsAndIgnoresBinaryFiles(t *testing.T) {
	r := newRepo(t)
	r.write("internal/whatsnew/media/demo.gif", "GIF89a\x00\x01\x02 fox \x00\xff\xfe fox-hash \x00")
	r.commit("demo")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	o := fleetOpts(r)
	o.Hosts = []string{"fox-dev"}
	for _, msg := range []string{"Deployed on fox today\n", "Name it fox-hash\n"} {
		wantProblem(t, hookMsg(t, o, msg), CheckPrivate, "commit message:1", `host "fox`)
	}
	wantOK(t, hookMsg(t, o, "Foxes are fine\n"), CheckPrivate)
}
