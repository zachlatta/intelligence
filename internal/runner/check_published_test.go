package runner

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A check that reads history reads the commits as they are published, wherever it runs.

// readsPublished is a check's command: base..HEAD is the commits that publishedRig made, oldest last.
const readsPublished = `test "$(git log --format=%s "$FROM..HEAD" | tr '\n' ' ')" = "fourth third second " && test "$(git rev-list --count "$FROM..HEAD")" = 3`

// publishedView makes three commits on dir's HEAD, the last with files, and gives dir a graft that hides the
// first of them and a replacement of the last, which has other files. base is the commit they are on.
func publishedView(t *testing.T, dir string, files, others map[string]string) (base, sha string) {
	t.Helper()
	g := &landRig{t: t}
	base = gitT(t, dir, "rev-parse", "HEAD")
	g.commit(dir, "second", map[string]string{"n.txt": "2\n"})
	third := g.commit(dir, "third", map[string]string{"n.txt": "3\n"})
	last := map[string]string{"n.txt": "4\n"}
	for name, body := range files {
		last[name] = body
	}
	other := g.commit(dir, "other", others)
	gitT(t, dir, "reset", "-q", "--hard", third)
	sha = g.commit(dir, "fourth", last)
	localView(t, dir, third, base, sha, other)
	if got := gitT(t, dir, "log", "--format=%s", base+"..HEAD"); !strings.HasSuffix(got, "\nother\nthird") { // after git's hint about grafts
		t.Fatalf("the rig's view has no effect: %q", got)
	}
	return base, sha
}

func TestTrainChecksReadCommitsAsPublished(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	base, sha := publishedView(t, g.clone, nil, map[string]string{"n.txt": "4\n"})
	h := GitHubTrain{Dir: t.TempDir(), Isolation: plainTrainChecks{}}
	c := GateCheck{Name: "history", Run: "FROM=" + base + "; " + readsPublished, Timeout: time.Minute, Required: true}
	if o, err := h.check(t.Context(), nil, g.clone, base, sha, c); err != nil || o.Result != GatePass {
		t.Errorf("a release's check: %+v %v", o, err)
	}
	r := &rebaser{env: h.local().env(), dir: g.clone, base: base, list: LandList{Build: c.Run}, o: RebaseOptions{isolation: plainTrainChecks{}}}
	if _, err := r.build(t.Context()); err != nil {
		t.Errorf("a release's build: %v", err)
	}
}

// One check gives the clone the graft and the replacement, and the next reads its history.
func TestOwnChecksReadCommitsAsPublished(t *testing.T) {
	t.Parallel()
	repo, src := repoWith(t, map[string]string{"a.txt": "a\n"})
	g := &landRig{t: t}
	base := gitT(t, src, "rev-parse", "HEAD")
	g.commit(src, "second", map[string]string{"n.txt": "2\n"})
	third := g.commit(src, "third", map[string]string{"n.txt": "3\n"})
	const view = `d=$(git rev-parse --path-format=absolute --git-common-dir) && mkdir -p "$d/info" && echo "$THIRD $FROM" > "$d/info/grafts" && ` +
		`other=$(GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com git commit-tree 'HEAD^{tree}' -p HEAD~1 -m other) && ` +
		`git update-ref "refs/replace/$(git rev-parse HEAD)" "$other" && ` +
		`test "$(env -u GIT_NO_REPLACE_OBJECTS -u GIT_GRAFT_FILE git log --format=%s "$FROM..HEAD" | tr '\n' ' ')" = "other third "`
	sha := g.commit(src, "fourth", map[string]string{
		"view.sh":    "THIRD=" + third + " FROM=" + base + "\n" + view + "\n",
		"history.sh": "FROM=" + base + "\n" + readsPublished + "\n",
		GatesFile:    "checks:\n  - {name: view, run: sh view.sh}\n  - {name: history, run: sh history.sh}\n"})
	for _, kind := range []string{ownGate, ownLand} {
		c := testConfig(t, repo)
		c.Try = true
		if err := os.MkdirAll(c.Work, 0o700); err != nil {
			t.Fatal(err)
		}
		packs := filepath.Join(c.IO, "packs")
		if _, err := writeTryCommit(t.Context(), gateEnv(t), src, "main", sha, base, packs); err != nil {
			t.Fatal(err)
		}
		res, err := mainOwnChecks(t.Context(), c, sha, base, packs, kind)
		if err != nil || len(res.Checks) != 2 || res.Checks[0].Result != GatePass || res.Checks[1].Result != GatePass {
			t.Errorf("%s: %+v %v", kind, res, err)
		}
	}
}

// publishedRun is a run's checkout with a view of its own, whose real last commit has the gates file.
func publishedRun(t *testing.T, gates, others string) (c *Config, base, sha string) {
	t.Helper()
	repo, _ := repoWith(t, map[string]string{"a.txt": "a\n"})
	c = testConfig(t, repo)
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	base = gitT(t, c.checkoutDir(), "rev-parse", "HEAD")
	base, sha = publishedView(t, c.checkoutDir(), map[string]string{GatesFile: gates, "history.sh": "FROM=" + base + "\n" + readsPublished + "\n"},
		map[string]string{GatesFile: others, "history.sh": "true\n"})
	return c, base, sha
}

// The runner reads the checks, and the checks read the history, of the commit as published.
func TestGateReadsCommitsAsPublished(t *testing.T) {
	t.Parallel()
	c, _, sha := publishedRun(t, "checks:\n  - {name: history, run: sh history.sh}\n", "checks:\n  - {name: other, run: 'true'}\n")
	res, err := mainGate(t.Context(), c, sha, filepath.Join(c.IO, "gate"), nil, nil)
	if err != nil || len(res.Checks) != 1 || res.Checks[0].Name != "history" || !res.Passed() {
		t.Fatalf("gate %+v %v", res, err)
	}
}

func TestVerifyReadsCommitsAsPublished(t *testing.T) {
	t.Parallel()
	var sha string
	deploy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, sha) }))
	t.Cleanup(deploy.Close)
	gates := "deploy_version_url: " + deploy.URL + "\nchecks:\n  - {name: history, run: sh history.sh, smoke: true}\n"
	c, base, landed := publishedRun(t, gates, "checks:\n  - {name: other, run: 'true'}\n")
	sha = landed
	res, err := mainVerify(t.Context(), c, sha, base, filepath.Join(c.IO, "verify"))
	if err != nil || res.Outcome != VerifyVerified || len(res.Checks) != 1 || res.Checks[0].Result != GatePass {
		t.Fatalf("verify %+v %v", res, err)
	}
}
