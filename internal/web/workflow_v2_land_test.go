package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayhealth"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// tryMove is sockMove without the test's Fatal, for moves made from several goroutines at once.
func (g *v2Rig) tryMove(run, agent, body string) (int, string, error) {
	sock := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://agent/api/workflow-runs/"+run+"/moves", strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(workflow.AgentHeader, agent)
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var out struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out.Message, nil
}

// landRun is one V2 run of a build → land workflow, at its build step with its orchestrator.
type landRun struct {
	id, orch, work string
}

// landRig starts n runs of a two-step V2 workflow (build, land) on the rig's repository, whose main
// declares a required check and a public check (.intelligence/gates.yaml).
func landRig(t *testing.T, n int) (*v2Rig, []landRun) {
	t.Helper()
	return landRigWith(t, n, "checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n")
}

// landRigWith is landRig with main's .intelligence/gates.yaml as given.
func landRigWith(t *testing.T, n int, gates string) (*v2Rig, []landRun) {
	t.Helper()
	return landRigOn(t, n, gates, workflow.Step{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land and deploy", Instructions: "Land it."})
}

// landRigOn is landRigWith with last as its workflow's second and last step.
func landRigOn(t *testing.T, n int, gates string, last workflow.Step) (*v2Rig, []landRun) {
	t.Helper()
	return landRigUsing(t, n, gates, last, nil)
}

// landRigUsing is landRigOn with host-a's runner and the server set up by setup and opts (newV2RigWith).
func landRigUsing(t *testing.T, n int, gates string, last workflow.Step, setup func(*runner.HostConfig, string), opts ...func(*Config)) (*v2Rig, []landRun) {
	t.Helper()
	g := newV2RigWith(t, setup, opts...)
	ctx := t.Context()
	if setup != nil {
		if err := gatewayhealth.Beat(ctx, g.d.Owner, "gw-1", "v", time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// The fake remote's main gets its checks.
	seed := filepath.Join(t.TempDir(), "seed")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", g.repo, seed)
	_ = os.MkdirAll(filepath.Join(seed, ".intelligence"), 0o755)
	if err := os.WriteFile(filepath.Join(seed, runner.GatesFile), []byte(gates), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "gates")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		last,
	}
	wf := g.workflow("Landing", d)
	var runs []landRun
	for i := range n {
		runs = append(runs, landRun{id: g.start(wf, fmt.Sprintf("Change %d", i))})
	}
	g.pass()
	g.deliver()
	var agents []map[string]any
	for i := range runs {
		r := &runs[i]
		if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, r.id).Scan(&r.orch); err != nil || r.orch == "" {
			t.Fatalf("run %d: orchestrator %q (%v)", i, r.orch, err)
		}
		r.work = filepath.Join(g.state, strings.ReplaceAll(r.id, "-", "")[:12], "work", "app")
		// The run's checkout has main as it was when the run started: catch up, as a builder would.
		e2eGit(t, r.work, "pull", "-q", "--rebase", "origin", "main")
		agents = append(agents, runAgent(r.orch, ""))
	}
	g.daemon.SetAgents(agents...)
	return g, runs
}

func (r landRun) commit(t *testing.T, msg string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(r.work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e2eGit(t, r.work, "add", ".")
	e2eGit(t, r.work, "commit", "-q", "-m", msg)
	return strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD"))
}

func (g *v2Rig) remoteGit(args ...string) string {
	g.t.Helper()
	return strings.TrimSpace(e2eGit(g.t, strings.TrimPrefix(g.repo, "file://"), args...))
}

// deliverUntil plays the host until done says so.
func (g *v2Rig) deliverUntil(what string, done func() bool) {
	g.t.Helper()
	for range 20 {
		if done() {
			return
		}
		g.deliver()
	}
	if !done() {
		g.t.Fatalf("never: %s", what)
	}
}

func (g *v2Rig) landStatuses() map[string]int {
	g.t.Helper()
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT status, count(*) FROM repo_land_requests GROUP BY status`)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		_ = rows.Scan(&s, &n)
		out[s] = n
	}
	return out
}

// Five V2 runs ask to land on one repository at once: the land service gives the repository's
// land lease to one at a time, each lands rebased on what the one before it pushed (rechecked,
// since main moved), and none asks Zach.
func TestV2LandServiceLandsConcurrentRunsSerially(t *testing.T) {
	t.Parallel()
	const n = 5
	g, runs := landRig(t, n)
	ctx := t.Context()
	before := g.remoteGit("rev-parse", "main")

	for i, r := range runs {
		r.commit(t, fmt.Sprintf("change %d", i), map[string]string{fmt.Sprintf("change-%d.txt", i): fmt.Sprintf("%d\n", i)})
		code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`)
		if code != http.StatusOK || !strings.Contains(msg, "intelligence workflow land --run "+r.id) {
			t.Fatalf("run %d into its land step: %d %s", i, code, msg)
		}
	}
	g.deliver() // the moves' checkpoints

	// All five ask at once.
	var wg sync.WaitGroup
	codes, msgs, errs := make([]int, n), make([]string, n), make([]error, n)
	for i, r := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], msgs[i], errs[i] = g.tryMove(r.id, r.orch, `{"move":"land"}`)
		}()
	}
	wg.Wait()
	for i := range runs {
		if errs[i] != nil || codes[i] != http.StatusOK || !strings.Contains(msgs[i], "Landing ") {
			t.Fatalf("run %d land: %d %q %v", i, codes[i], msgs[i], errs[i])
		}
	}
	var live int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("%d live leases after five asks, want one (%v)", live, err)
	}
	if st := g.landStatuses(); st["landing"] != 1 || st["waiting"] != n-1 {
		t.Fatalf("requests: %v", st)
	}
	// Asking again says where it stands, and adds nothing.
	if code, msg := g.sockMove(runs[0].id, runs[0].orch, `{"move":"land"}`); code != http.StatusOK || !strings.Contains(msg, "Landing ") {
		t.Fatalf("land again: %d %s", code, msg)
	}
	// Leaving the land step while its land is in flight is refused.
	if code, msg := g.sockMove(runs[0].id, runs[0].orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "land") {
		t.Fatalf("next while landing: %d %s", code, msg)
	}

	g.deliverUntil("every run landed", func() bool { return g.landStatuses()["landed"] == n })

	// One lease at a time: each was taken after the one before it was released.
	rows, err := g.d.Owner.Query(ctx, `SELECT acquired_at, released_at FROM repo_land_leases ORDER BY acquired_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	var spans [][2]time.Time
	for rows.Next() {
		var a time.Time
		var r *time.Time
		if err := rows.Scan(&a, &r); err != nil || r == nil {
			t.Fatalf("lease %v released %v (%v)", a, r, err)
		}
		spans = append(spans, [2]time.Time{a, *r})
	}
	rows.Close()
	if len(spans) != n {
		t.Fatalf("%d leases, want %d", len(spans), n)
	}
	for i := 1; i < len(spans); i++ {
		if spans[i][0].Before(spans[i-1][1]) {
			t.Fatalf("lease %d taken at %v, before lease %d was released at %v", i, spans[i][0], i-1, spans[i-1][1])
		}
	}

	// main has every change, one after another, on top of where it was: no merge, no force.
	if got := g.remoteGit("rev-list", "--count", before+"..main"); got != fmt.Sprint(n) {
		t.Fatalf("main gained %s commits, want %d", got, n)
	}
	if merges := g.remoteGit("rev-list", "--merges", "main"); merges != "" {
		t.Fatalf("merges on main: %s", merges)
	}
	files := g.remoteGit("ls-tree", "--name-only", "main")
	for i := range n {
		if !strings.Contains(files, fmt.Sprintf("change-%d.txt", i)) {
			t.Fatalf("main lacks change %d: %s", i, files)
		}
	}
	var rechecked int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE rechecked) FROM repo_land_requests WHERE status = 'landed'`).Scan(&rechecked); err != nil || rechecked < n-1 {
		t.Fatalf("%d rechecked lands, want every one after the first (%v)", rechecked, err)
	}

	// No human ask: every run is still running at its land step, and each orchestrator heard it landed.
	for i, r := range runs {
		status, _, step := g.run(r.id)
		if status != workflow.Running || step != 1 {
			t.Fatalf("run %d: %s at step %d", i, status, step)
		}
		var asks, told int
		_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, r.id).Scan(&asks)
		_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 AND args->>'text' LIKE 'Landed %'`,
			r.orch).Scan(&told)
		if asks != 0 || told != 1 {
			t.Fatalf("run %d: %d asks, %d landed messages", i, asks, told)
		}
		if code, msg := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK || !strings.HasPrefix(msg, "Landed ") {
			t.Fatalf("run %d land after landing: %d %s", i, code, msg)
		}
		g.seenLive(r.id)
		if code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"landed"}`); code != http.StatusOK {
			t.Fatalf("run %d next after landing: %d %s", i, code, msg)
		}
	}
}

// Two runs change the same line: the first lands, and the second's rebase conflicts. The land
// service sends it back to Build with the conflict text, lands nothing for it, and gives the lease
// up. After the run fixes it on top of main, it lands.
func TestV2LandConflictSendsBackToBuild(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 2)
	ctx := t.Context()
	a, b := runs[0], runs[1]
	a.commit(t, "reword", map[string]string{"README.md": "hello from a\n"})
	b.commit(t, "reword too", map[string]string{"README.md": "hello from b\n"})
	for _, r := range runs {
		if code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
			t.Fatalf("into land: %d %s", code, msg)
		}
	}
	if code, msg := g.sockMove(a.id, a.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("a land: %d %s", code, msg)
	}
	g.deliverUntil("a landed", func() bool { return g.landStatuses()["landed"] == 1 })
	landedA := g.remoteGit("rev-parse", "main")

	if code, msg := g.sockMove(b.id, b.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("b land: %d %s", code, msg)
	}
	g.deliverUntil("b refused", func() bool { return g.landStatuses()["conflict"] == 1 })
	if got := g.remoteGit("rev-parse", "main"); got != landedA {
		t.Fatalf("main moved to %s on a conflict", got)
	}
	var live int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`).Scan(&live)
	if live != 0 {
		t.Fatalf("%d leases still held", live)
	}
	status, _, step := g.run(b.id)
	if status != workflow.Running || step != 0 {
		t.Fatalf("b is %s at step %d, want running at its build step", status, step)
	}
	var detail string
	var sentBack bool
	if err := g.d.Owner.QueryRow(ctx, `SELECT detail, sent_back FROM repo_land_requests WHERE run_id = $1`, b.id).Scan(&detail, &sentBack); err != nil || !sentBack {
		t.Fatalf("b's request: sent back %t (%v)", sentBack, err)
	}
	var told string
	if err := g.d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1
		AND args->>'text' LIKE 'The land service sent this run back%' ORDER BY created_at DESC LIMIT 1`, b.orch).Scan(&told); err != nil {
		t.Fatalf("b's orchestrator was not told: %v", err)
	}
	for _, want := range []string{"README.md", "<<<<<<<", "hello from a", "hello from b", "step 1 (Do the work)"} {
		if !strings.Contains(detail, want) && want != "step 1 (Do the work)" {
			t.Errorf("the conflict text lacks %q:\n%s", want, detail)
		}
		if !strings.Contains(told, want) {
			t.Errorf("the orchestrator's message lacks %q:\n%s", want, told)
		}
	}
	var backs int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'back' AND text LIKE '%<<<<<<<%'`, b.id).Scan(&backs)
	if backs != 1 {
		t.Fatalf("%d back events with the conflict", backs)
	}

	// The fix, on top of main: it lands.
	e2eGit(t, b.work, "fetch", "-q", "origin")
	e2eGit(t, b.work, "reset", "-q", "--hard", "origin/main")
	b.commit(t, "reword after a", map[string]string{"README.md": "hello from a and b\n"})
	if code, msg := g.sockMove(b.id, b.orch, `{"move":"next","summary":"resolved"}`); code != http.StatusOK {
		t.Fatalf("b back into land: %d %s", code, msg)
	}
	if code, msg := g.sockMove(b.id, b.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("b land again: %d %s", code, msg)
	}
	g.deliverUntil("b landed", func() bool { return g.landStatuses()["landed"] == 2 })
	if body := g.remoteGit("show", "main:README.md"); body != "hello from a and b" {
		t.Fatalf("main's README: %q", body)
	}
}

// The same reason sends a run back to Build twice; the third time its orchestrator is told to ask
// Zach instead, and the run stays at its land step.
func TestV2LandAsksZachAfterTheThirdSendBack(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 2)
	ctx := t.Context()
	a, b := runs[0], runs[1]
	a.commit(t, "reword", map[string]string{"README.md": "hello from a\n"})
	b.commit(t, "reword too", map[string]string{"README.md": "hello from b\n"})
	for _, r := range runs {
		if code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
			t.Fatalf("into land: %d %s", code, msg)
		}
	}
	g.sockMove(a.id, a.orch, `{"move":"land"}`)
	g.deliverUntil("a landed", func() bool { return g.landStatuses()["landed"] == 1 })
	for i := 1; i <= 3; i++ {
		if code, msg := g.sockMove(b.id, b.orch, `{"move":"land"}`); code != http.StatusOK {
			t.Fatalf("land %d: %d %s", i, code, msg)
		}
		g.deliverUntil("b refused", func() bool { return g.landStatuses()["conflict"] == i })
		_, _, step := g.run(b.id)
		if i < 3 {
			if step != 0 {
				t.Fatalf("send-back %d left b at step %d", i, step)
			}
			// Back at land with the same commit, unfixed.
			if code, msg := g.sockMove(b.id, b.orch, `{"move":"next","summary":"try again"}`); code != http.StatusOK {
				t.Fatalf("back into land: %d %s", code, msg)
			}
			continue
		}
		if step != 1 {
			t.Fatalf("the third conflict sent b back to step %d", step)
		}
	}
	var told string
	if err := g.d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1
		AND args->>'text' LIKE 'Landing %' ORDER BY created_at DESC LIMIT 1`, b.orch).Scan(&told); err != nil ||
		!strings.Contains(told, "intelligence workflow ask") || !strings.Contains(told, "<<<<<<<") {
		t.Fatalf("the third conflict's message: %q (%v)", told, err)
	}
}

// When the land service lands a run, every other live run on the repository is told at once with
// the landed range and what it changed, so its builder can rebase during the build; runs at their
// own land step, which the land service rebases as it lands them, are not.
func TestV2LandTellsTheOtherLiveRunsOnTheRepository(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 3)
	ctx := t.Context()
	a, b, c := runs[0], runs[1], runs[2]
	a.commit(t, "rename", map[string]string{"one.txt": "1\n", "two.txt": "2\n"})
	c.commit(t, "queue up", map[string]string{"c.txt": "c\n"})
	for _, r := range []landRun{a, c} {
		if code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
			t.Fatalf("into land: %d %s", code, msg)
		}
	}
	if code, msg := g.sockMove(a.id, a.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("a land: %d %s", code, msg)
	}
	if code, msg := g.sockMove(c.id, c.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("c land: %d %s", code, msg)
	}
	g.deliverUntil("a landed", func() bool { return g.landStatuses()["landed"] >= 1 })
	var base, landed string
	if err := g.d.Owner.QueryRow(ctx, `SELECT base_sha, landed_sha FROM repo_land_requests WHERE run_id = $1`, a.id).Scan(&base, &landed); err != nil {
		t.Fatal(err)
	}
	// c may land too before this reads: b then has two notices, and this one is a's.
	var told string
	if err := g.d.Owner.QueryRow(ctx, `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1
		AND args->>'text' LIKE 'Another run landed%' AND strpos(args->>'text', $2) > 0`, b.orch, "Run "+a.id).Scan(&told); err != nil {
		t.Fatalf("b's orchestrator was not told: %v", err)
	}
	for _, want := range []string{a.id, base[:12] + ".." + landed[:12], "2 files changed", "no files renamed or moved"} {
		if !strings.Contains(told, want) {
			t.Errorf("b's message lacks %q:\n%s", want, told)
		}
	}
	var others int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' IN ($1, $2)
		AND args->>'text' LIKE 'Another run landed%'`, a.orch, c.orch).Scan(&others)
	if others != 0 {
		t.Fatalf("%d notices went to the landing run or the one waiting to land", others)
	}
}
