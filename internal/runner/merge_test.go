package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const mergeGates = "checks:\n  - name: unit\n    run: test ! -f broken.txt\n"

func mergeRepo(t *testing.T, extra map[string]string) *trainTestRepo {
	t.Helper()
	files := map[string]string{GatesFile: mergeGates, "app.txt": "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n"}
	for k, v := range extra {
		files[k] = v
	}
	repo := newTrainTestRepo(t, ReleaseRules{}, "", "", files)
	// No file of the older queue: a repository needs none to have its branches merged.
	gitT(t, repo.work, "rm", "-q", ReleaseFile)
	gitT(t, repo.work, "commit", "-q", "-m", "no release file")
	gitT(t, repo.work, "push", "-q", "origin", "HEAD:refs/heads/main")
	repo.base = repo.remoteMain()
	return repo
}

func prepareMerge(t *testing.T, repo *trainTestRepo, item ContainerTrainItem, bundles string) (TrainPrepareOutput, TrainPushInput) {
	t.Helper()
	spec := &MergeSpec{BranchID: 7, Message: MergeMessage(item.Title, "main")}
	work := filepath.Join(t.TempDir(), "w", "train")
	out, err := TrainPrepare(t.Context(), TrainPrepareInput{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main",
		Items: []ContainerTrainItem{item}, BundlesDir: bundles, WorkDir: work, Merge: spec})
	if err != nil {
		t.Fatal(err)
	}
	return out, TrainPushInput{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Base: out.Base, Tip: out.Tip, WorkDir: work, Merge: spec, Head: item.HeadSHA}
}

// A pushed branch is merged as Git merges it: the original commits stay, under one merge commit.
func TestMergeKeepsTheOriginalCommits(t *testing.T) {
	t.Parallel()
	repo := mergeRepo(t, nil)
	bundles := t.TempDir()
	item, _ := repo.makeItem(1, 0, "Add a page", map[string]string{"page.txt": "new\n"}, bundles)
	moved := repo.advanceMain("something else", map[string]string{"other.txt": "x\n"})

	out, push := prepareMerge(t, repo, item, bundles)
	if out.Outcome != TrainOutcomeReady || out.Base != moved || out.Items[0].Commits != 2 {
		t.Fatalf("prepare: %+v", out)
	}
	if out.Deploy != nil {
		t.Fatalf("a repository that declares no deploy has %+v", out.Deploy)
	}
	pushed, err := TrainPush(t.Context(), push)
	if err != nil || pushed.Outcome != TrainOutcomePushed {
		t.Fatalf("push: %+v %v", pushed, err)
	}
	log := gitT(t, repo.remote, "log", "--format=%s", "main")
	if parents := gitT(t, repo.remote, "show", "-s", "--format=%P", "main"); strings.TrimSpace(parents) != moved+" "+item.HeadSHA {
		t.Fatalf("parents %q", parents)
	}
	if !strings.HasPrefix(log, "Merge into main: Add a page\n") || !strings.Contains(log, "\nAdd a page\n") {
		t.Fatalf("history:\n%s", log)
	}
}

func TestMergeStopsOnAConflictAFailedCheckAndWhatIsThere(t *testing.T) {
	t.Parallel()
	repo := mergeRepo(t, nil)
	bundles := t.TempDir()
	edit, _ := repo.makeItem(1, 0, "Edit", map[string]string{"app.txt": "ONE\n"}, bundles)
	broken, _ := repo.makeItem(2, 0, "Break", map[string]string{"broken.txt": "x\n"}, bundles)
	main := repo.advanceMain("theirs", map[string]string{"app.txt": "1\n"})

	out, _ := prepareMerge(t, repo, edit, bundles)
	if out.Outcome != TrainOutcomeConflict || !slices.Equal(out.Items[0].ConflictFiles, []string{"app.txt"}) {
		t.Fatalf("conflict: %+v", out)
	}
	out, _ = prepareMerge(t, repo, broken, bundles)
	if out.Outcome != TrainOutcomeChecksFailed || out.CulpritRunID != broken.RunID {
		t.Fatalf("failed check: %+v", out)
	}
	gitT(t, repo.work, "push", "-q", "origin", broken.HeadSHA+":refs/heads/seen")
	there := ContainerTrainItem{RunID: broken.RunID, BundleID: edit.BundleID, HeadSHA: repo.base, Title: "Old"}
	if out, _ = prepareMerge(t, repo, there, bundles); out.Outcome != TrainOutcomeNotRun || out.Items[0].Status != PlanOnMain {
		t.Fatalf("already there: %+v", out)
	}
	if got := repo.remoteMain(); got != main {
		t.Fatalf("main moved to %s", got)
	}
}

// The step that pushes makes the merge again. What a check's code put in its place is not pushed.
func TestMergePushesOnlyTheApprovedMerge(t *testing.T) {
	t.Parallel()
	repo := mergeRepo(t, nil)
	bundles := t.TempDir()
	item, _ := repo.makeItem(1, 0, "Add a page", map[string]string{"page.txt": "new\n"}, bundles)
	out, push := prepareMerge(t, repo, item, bundles)
	if out.Outcome != TrainOutcomeReady {
		t.Fatalf("prepare: %+v", out)
	}
	env := queueIdentity(os.Environ())
	if err := os.WriteFile(filepath.Join(push.WorkDir, "smuggled.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, push.WorkDir, "add", "-A")
	if _, err := git(t.Context(), env, push.WorkDir, "commit", "-q", "--amend", "--no-edit"); err != nil {
		t.Fatal(err)
	}
	swapped := push
	swapped.Tip = strings.TrimSpace(gitT(t, push.WorkDir, "rev-parse", "HEAD"))
	got, err := TrainPush(t.Context(), swapped)
	if err != nil || got.Outcome != TrainOutcomeNotRun || !strings.Contains(got.Detail, "not the approved merge") {
		t.Fatalf("a swapped merge: %+v %v", got, err)
	}
	other := push
	other.Head = repo.base
	gitT(t, push.WorkDir, "checkout", "-q", "--detach", push.Tip)
	if got, err := TrainPush(t.Context(), other); err != nil || got.Outcome != TrainOutcomeNotRun {
		t.Fatalf("the merge of another commit: %+v %v", got, err)
	}
	if repo.remoteMain() != repo.base {
		t.Fatal("main moved")
	}
	if got, err := TrainPush(t.Context(), push); err != nil || got.Outcome != TrainOutcomePushed {
		t.Fatalf("the merge itself: %+v %v", got, err)
	}
}

// A newer migration on the target, and a file that both changed: the merge gives the branch's migration a later
// time by itself, everywhere the change names it, keeps the approved commit, and nothing goes back to its run.
func TestMergeRenamesAnOvertakenMigrationBesideAnOverlappingFile(t *testing.T) {
	t.Parallel()
	lines := func(first, last string) string {
		return first + "\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n" + last + "\n"
	}
	repo := mergeRepo(t, map[string]string{
		migrationsDir + "20260101T0000_first.sql": "CREATE TABLE first (id int);\n",
		"app.txt": lines("one", "nine"),
	})
	bundles := t.TempDir()
	item, _ := repo.makeItem(1, 0, "Add mine", map[string]string{
		migrationsDir + "20260102T0000_mine.sql": "CREATE TABLE mine (id int);\n",
		"app.txt":                                lines("one, from 20260102T0000_mine", "nine"),
	}, bundles)
	approved, err := PatchIDs(t.Context(), queueIdentity(os.Environ()), repo.work, repo.base, item.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	repo.advanceMain("theirs", map[string]string{
		migrationsDir + "20260103T0000_theirs.sql": "CREATE TABLE theirs (id int);\n",
		"app.txt": lines("one", "NINE"),
	})

	out, push := prepareMerge(t, repo, item, bundles)
	if out.Outcome != TrainOutcomeReady || len(out.Items[0].Migrations) != 1 {
		t.Fatalf("prepare: %+v", out)
	}
	pushed, err := TrainPush(t.Context(), push)
	if err != nil || pushed.Outcome != TrainOutcomePushed {
		t.Fatalf("push: %+v %v", pushed, err)
	}
	move := out.Items[0].Migrations[0]
	files := gitT(t, repo.remote, "ls-tree", "--name-only", "main", migrationsDir)
	if move.From != "20260102T0000_mine.sql" || move.To <= "20260103T0000_theirs.sql" || strings.Contains(files, move.From) || !strings.Contains(files, move.To) {
		t.Fatalf("moved %+v, and main has\n%s", move, files)
	}
	app := gitT(t, repo.remote, "show", "main:app.txt")
	if !strings.HasPrefix(app, "one, from "+strings.TrimSuffix(move.To, ".sql")+"\n") || !strings.Contains(app, "NINE") {
		t.Fatalf("app.txt:\n%s", app)
	}
	if strings.TrimSpace(gitT(t, repo.remote, "show", "-s", "--format=%P", "main")) != out.Base+" "+item.HeadSHA {
		t.Fatal("the approved commit is not in the merge as it was")
	}
	merged, err := PatchIDs(t.Context(), queueIdentity(os.Environ()), repo.remote, out.Base, out.Tip)
	if err != nil || !slices.Equal(approved, merged) {
		t.Fatalf("the merge is not the approved change: %v\n%v\n%v", err, approved, merged)
	}
	// The range that was pushed is held to the strict order.
	policy := migrationPolicy{live: out.Base}
	changed, err := changedPaths(t.Context(), queueIdentity(os.Environ()), repo.remote, out.Base, out.Tip)
	if err != nil {
		t.Fatal(err)
	}
	if why, _, err := policy.screen(t.Context(), queueIdentity(os.Environ()), repo.remote, out.Base, out.Tip, changed, true); err != nil || why != "" {
		t.Fatalf("strict order: %q %v", why, err)
	}
	if why, _, err := policy.screen(t.Context(), queueIdentity(os.Environ()), repo.work, out.Base, item.HeadSHA, []string{migrationsDir + "20260102T0000_mine.sql"}, true); err != nil || !strings.Contains(why, "precedes") {
		t.Fatalf("the branch by itself is out of order, and the strict check says %q %v", why, err)
	}
}

// mergeServer answers a host that merges one branch, and counts what it asked.
type mergeServer struct {
	*httptest.Server
	mints, leases, revokes atomic.Int32
	onLease                func(TrainLeaseRequest) TrainLeaseResponse
}

func newMergeServer(t *testing.T, bundle []byte) *mergeServer {
	t.Helper()
	s := &mergeServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/credentials") && !strings.Contains(r.URL.Path, "revoke"):
			s.mints.Add(1)
			_ = json.NewEncoder(w).Encode(TrainCredential{RootToken: "irt_" + strings.Repeat("a", 32), GatewayToken: "igt_" + strings.Repeat("b", 32),
				GatewayURL: "https://gateway.example.test", ExpiresAt: time.Now().Add(time.Hour)})
		case strings.Contains(r.URL.Path, "/bundles/"):
			_, _ = w.Write(bundle)
		case strings.HasSuffix(r.URL.Path, "/acquire-lease"):
			s.leases.Add(1)
			var req TrainLeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			res := TrainLeaseResponse{Acquired: true, LeaseID: "lease-1", PushGatewayToken: "igt_" + strings.Repeat("p", 32), ExpiresAt: time.Now().Add(time.Minute)}
			if s.onLease != nil {
				res = s.onLease(req)
			}
			_ = json.NewEncoder(w).Encode(res)
		case strings.HasSuffix(r.URL.Path, "/revoke-credentials"):
			s.revokes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// A worker that stopped before its push does the work again when the command comes again, and pushes once. One that
// may have pushed runs nothing again.
func TestMergeWorkerRestartNeverPushesTwice(t *testing.T) {
	t.Parallel()
	repo := mergeRepo(t, nil)
	item, raw := repo.makeItem(1, 0, "Add a page", map[string]string{"page.txt": "new\n"}, "")
	srv := newMergeServer(t, raw)
	eng, net := &trainFakeEngine{}, &trainFakeNetwork{}
	m, state := newTrainTestManager(t, srv.URL, eng, net)
	args := ContainerTrainArgs{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", Image: testTrainImg,
		Items: []ContainerTrainItem{item}, CPUs: 1, Merge: &MergeSpec{BranchID: 7, Message: "Merge into main: Add a page"}}

	// The first delivery's worker was gone during the checks: its receipt says that it was preparing.
	receipt := filepath.Join(state, "train", testTrainID+".json")
	if err := os.MkdirAll(filepath.Dir(receipt), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeTrainRecord(receipt, trainRecord{Binding: trainBindingFor(testTrainCmd, args), State: trainStatePreparing, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	res, err := m.Train(t.Context(), testTrainCmd, 2, args)
	if err != nil || res.Outcome != TrainOutcomePushed || repo.remoteMain() != res.Tip {
		t.Fatalf("redelivered before its push: %+v %v", res, err)
	}
	again, err := m.Train(t.Context(), testTrainCmd, 3, args)
	if err != nil || !again.Replayed || again.Tip != res.Tip || srv.leases.Load() != 1 {
		t.Fatalf("redelivered after its push: %+v %v, %d leases", again, err, srv.leases.Load())
	}
	// The same command for another commit is not this receipt's.
	other := args
	other.Merge = &MergeSpec{BranchID: 8, Message: "Merge into main: Another"}
	if res, err := m.Train(context.Background(), testTrainCmd, 4, other); err != nil || res.Outcome != TrainOutcomeUncertain {
		t.Fatalf("another merge under the same receipt: %+v %v", res, err)
	}
	if err := writeTrainRecord(receipt, trainRecord{Binding: trainBindingFor(testTrainCmd, args), State: trainStatePushing, StartedAt: time.Now(),
		LeaseID: "lease-1", Base: res.Base, Tip: res.Tip}); err != nil {
		t.Fatal(err)
	}
	if res, err := m.Train(t.Context(), testTrainCmd, 5, args); err != nil || res.Outcome != TrainOutcomeUncertain || srv.leases.Load() != 1 {
		t.Fatalf("redelivered while its push was out: %+v %v", res, err)
	}
}

// The deploy is looked at in a container of its own, with no run.
func TestMergeLooksAtTheDeploy(t *testing.T) {
	t.Parallel()
	version := "nothing yet"
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(version)) }))
	t.Cleanup(site.Close)
	repo := mergeRepo(t, map[string]string{GatesFile: "deploy_version_url: " + site.URL + "\ndeploy_timeout: 1s\n" + mergeGates +
		"  - name: smoke\n    run: test -n \"$INTELLIGENCE_DEPLOY_SHA\"\n    smoke: true\n"})
	bundles := t.TempDir()
	item, _ := repo.makeItem(1, 0, "Add a page", map[string]string{"page.txt": "new\n"}, bundles)
	out, push := prepareMerge(t, repo, item, bundles)
	if out.Outcome != TrainOutcomeReady || out.Deploy == nil || out.Deploy.VersionURL != site.URL {
		t.Fatalf("prepare: %+v", out)
	}
	if got, err := TrainPush(t.Context(), push); err != nil || got.Outcome != TrainOutcomePushed {
		t.Fatalf("push: %+v %v", got, err)
	}
	look := func() TrainPrepareOutput {
		t.Helper()
		got, err := TrainPrepare(t.Context(), TrainPrepareInput{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main", BundlesDir: bundles,
			WorkDir: filepath.Join(t.TempDir(), "w", "train"), Merge: &MergeSpec{BranchID: 7, Sha: out.Tip, Base: out.Base}})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := look(); got.Outcome != TrainOutcomeNotLive || !strings.Contains(got.Detail, "never reported") {
		t.Fatalf("not deployed: %+v", got)
	}
	version = out.Tip
	if got := look(); got.Outcome != TrainOutcomeLive || len(got.Checks) != 1 {
		t.Fatalf("deployed: %+v", got)
	}
}
