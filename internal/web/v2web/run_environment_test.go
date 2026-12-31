package v2web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// serviceE2EEngine is fakeEngine with services: containers that are ready at once.
type serviceE2EEngine struct {
	*fakeEngine
	smu      sync.Mutex
	services map[string]runner.ServiceSpec
	ever     []string // every one started, in order
}

func (e *serviceE2EEngine) started() []string {
	e.smu.Lock()
	defer e.smu.Unlock()
	return slices.Clone(e.ever)
}

func (e *serviceE2EEngine) PullPublic(context.Context, string) error { return nil }

func (e *serviceE2EEngine) HasImage(context.Context, string) bool { return true }

func (e *serviceE2EEngine) RemoveUnusedImage(context.Context, string) (bool, error) {
	return false, nil
}

func (e *serviceE2EEngine) RunService(_ context.Context, s runner.ServiceSpec) error {
	e.smu.Lock()
	defer e.smu.Unlock()
	e.services[s.Name()] = s
	e.ever = append(e.ever, s.Name())
	return nil
}

func (e *serviceE2EEngine) remove(gone func(runner.ServiceSpec) bool) {
	e.smu.Lock()
	defer e.smu.Unlock()
	for n, s := range e.services {
		if gone(s) {
			delete(e.services, n)
		}
	}
}

func (e *serviceE2EEngine) RemoveServices(_ context.Context, run string, gen int) error {
	e.remove(func(s runner.ServiceSpec) bool { return s.RunID == run && s.Generation == gen })
	return nil
}

func (e *serviceE2EEngine) RemoveRun(ctx context.Context, run string) error {
	e.remove(func(s runner.ServiceSpec) bool { return s.RunID == run })
	return e.fakeEngine.RemoveRun(ctx, run)
}

func (e *serviceE2EEngine) names() []string {
	e.smu.Lock()
	defer e.smu.Unlock()
	var out []string
	for n := range e.services {
		out = append(out, n)
	}
	return out
}

func (e *serviceE2EEngine) Running(ctx context.Context, c string) (bool, error) {
	if slices.Contains(e.names(), c) {
		return true, nil
	}
	return e.fakeEngine.Running(ctx, c)
}

func (e *serviceE2EEngine) Exec(ctx context.Context, c, user, dir string, argv []string) (runner.ExecResult, error) {
	if slices.Contains(e.names(), c) {
		return runner.ExecResult{}, nil
	}
	return e.fakeEngine.Exec(ctx, c, user, dir, argv)
}

// newEnvironmentRig is a V2 rig whose repository has files on main.
func newEnvironmentRig(t *testing.T, files map[string]string) (*v2Rig, *serviceE2EEngine) {
	t.Helper()
	eng := &serviceE2EEngine{services: map[string]runner.ServiceSpec{}}
	g := newV2RigWith(t, func(c *runner.HostConfig, bare string) {
		src := filepath.Join(t.TempDir(), "src")
		e2eGit(t, bare, "clone", "-q", bare, src)
		for name, body := range files {
			p := filepath.Join(src, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		e2eGit(t, src, "add", ".")
		e2eGit(t, src, "commit", "-q", "-m", "environment")
		e2eGit(t, src, "push", "-q", "origin", "main")
		eng.fakeEngine, _ = c.Engine.(*fakeEngine)
		c.Engine = eng
	})
	return g, eng
}

const e2eServiceImage = "docker.io/library/postgres@sha256:"

func environmentYAML(memoryMB, rest string) string {
	return "version: 1\nservices:\n  - name: postgres\n    image: " + e2eServiceImage + strings.Repeat("a", 64) +
		"\n    ready: pg_isready\n    memoryMB: " + memoryMB + "\n" + rest
}

func (g *v2Rig) startFixed(t *testing.T) string {
	t.Helper()
	run := g.start(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Add a feature")
	g.pass()
	g.deliver()
	return run
}

// A V2 run of a repository with an environment starts with it ready: pinned, its services running
// and booked, its setup and check done, each phase timed in run_container_events, all of it
// readable with SQL and shown on its page with what is not applied yet. A gate's checks see the
// services and values. The services go when the run ends.
func TestV2RunStartsWithItsEnvironment(t *testing.T) {
	t.Parallel()
	file := environmentYAML("1024", "env: {APP_DATABASE: \"postgresql://postgres:postgres@postgres/app\"}\nsetup: [\"echo $APP_DATABASE > ready.txt\"]\ncheck: test -s ready.txt\n"+
		"packages: [ffmpeg]\nsecrets: [{name: maps-key, why: the live map tests}]\n")
	g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: file, ".gitignore": "ready.txt\n",
		runner.GatesFile: "checks:\n  - name: database\n    run: test \"$APP_DATABASE\" = postgresql://postgres:postgres@postgres/app\n"})
	ctx := t.Context()
	run := g.startFixed(t)
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("the run is %s", status)
	}
	if got := eng.names(); len(got) != 1 || !strings.HasSuffix(got[0], "-g0-postgres") {
		t.Fatalf("services %v", got)
	}
	var phases, notApplied, source string
	var mem, booked, own int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT string_agg(phase, ',' ORDER BY id) FROM run_container_events WHERE run_id = $1`, run).Scan(&phases); err != nil {
		t.Fatal(err)
	}
	if phases != "creating,cloning,services,setup,check,starting,ready" && phases != "creating,cloning,services,setup,check,ready" && phases != "creating,services,setup,check,ready" {
		t.Fatalf("phases %s", phases)
	}
	if err := g.d.Owner.QueryRow(ctx, `SELECT e.source, array_to_string(e.not_applied, ','), e.services_mem, p.services_mem, p.req_mem
		FROM run_environments e JOIN run_placements p USING (run_id) WHERE run_id = $1`, run).Scan(&source, &notApplied, &mem, &booked, &own); err != nil {
		t.Fatal(err)
	}
	if source != file || notApplied != "packages" || mem != 1<<30 || booked != 1<<30 || own != 4<<30 {
		t.Fatalf("recorded %q %s, %d, booked %d beside %d", source, notApplied, mem, booked, own)
	}
	// With no secret broker the run starts all the same; nothing was asked for or granted for the
	// file's secret, and it has no value anywhere.
	for _, table := range []string{"secret_catalog", "secret_grants", "secret_requests", "secret_approvals", "secret_events", "secret_policy_events",
		"workflow_run_secrets", "workflow_run_secret_fetches", "commands", "workflow_run_events"} {
		if n := countRows(t, g.d, `SELECT count(*) FROM `+table+` x WHERE x::text LIKE '%maps-key%'`); n != 0 {
			t.Errorf("%s has %d rows with the file's secret", table, n)
		}
	}
	page := call(t, g.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
	for _, want := range []string{`id="run-environment"`, "service, up to 1024 MB", "test -s ready.txt", "Not applied yet: packages.", `data-secret-state="not_registered"`, "maps-key", "the live map tests", `href="/proxy-secrets#repos"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the run's page lacks %q", want)
		}
	}
	res, err := g.m.Gate(ctx, run, "env-gate-1", e2eGit(t, filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app"), "rev-parse", "HEAD"), nil, nil)
	if err != nil || !res.Passed() || len(res.Checks) != 1 {
		t.Fatalf("gate %+v (%v)", res, err)
	}
	g.move(run, `{"move":"fail","why":"done with it"}`)
	g.deliver()
	if got := eng.names(); len(got) != 0 {
		t.Fatalf("the ended run left %v", got)
	}
}

// A setup that fails fails the run at once, with why, and is not taken for a passing fault to
// retry, whatever its output says.
func TestV2RunWhoseSetupFails(t *testing.T) {
	t.Parallel()
	g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("64", "setup: [\"echo connection reset by peer: timed out; exit 9\"]\n")})
	run := g.startFixed(t)
	var status, errText string
	var retries int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, error, start_retries FROM workflow_runs WHERE id = $1`, run).Scan(&status, &errText, &retries); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Failed || retries != 0 || !strings.Contains(errText, "failed (exit 9)") || !strings.Contains(errText, "timed out") {
		t.Fatalf("%s after %d retries: %s", status, retries, errText)
	}
	if got := eng.names(); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
}

// Only the host's own word sends a run back to its pool for want of room. A setup that prints it, or
// writes it as the run's status, fails the run and says why.
func TestV2RunWhoseSetupClaimsThereIsNoRoom(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]string{
		"printed":       "echo \"" + runner.NoServiceRoom + "try again\"; exit 1",
		"as the status": "echo '{\"phase\":\"failed\",\"error\":\"" + strings.ReplaceAll(runner.NoServiceRoom, "'", "\\u0027") + "try again\"}' > \"$(cat \"$HOME/io\")/" + runner.StatusName + "\"; sleep 5; exit 1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("64", "setup: [sh ./claim]\n"), "claim": setup + "\n"})
			run := g.start(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Add a feature")
			dir := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12])
			if err := os.MkdirAll(filepath.Join(dir, "work", "home"), 0o700); err != nil { // where the container's io directory is, in this rig
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "work", "home", "io"), []byte(filepath.Join(dir, "io")), 0o600); err != nil {
				t.Fatal(err)
			}
			g.pass()
			g.deliver()
			var status, errText string
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, error FROM workflow_runs WHERE id = $1`, run).Scan(&status, &errText); err != nil {
				t.Fatal(err)
			}
			if status != workflow.Failed || !strings.Contains(errText, "try again") {
				t.Fatalf("the run is %s: %q", status, errText)
			}
			if got := eng.names(); len(got) != 0 {
				t.Fatalf("left %v", got)
			}
		})
	}
}

// A host with no room for a run's services sends the run back to its pool; it starts there once
// there is room for both, in a new container with its services. One no host could ever take fails.
func TestV2RunWaitsForRoomForItsServices(t *testing.T) {
	t.Parallel()
	g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("8192", "")})
	ctx := t.Context()
	set := func(gib int64) {
		if _, err := g.d.Owner.Exec(ctx, `UPDATE hosts SET mem_total = $1::bigint << 30 WHERE name = 'host-a'`, gib); err != nil {
			t.Fatal(err)
		}
	}
	set(16) // 14 GiB to give
	other := g.start(g.workflow("Other", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Other work")
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', host = 'host-a' WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE run_placements SET host = 'host-a' WHERE run_id = $1`, other); err != nil {
		t.Fatal(err)
	}
	run := g.startFixed(t)
	status, host, _ := g.run(run)
	if status != workflow.Queued || host != "" || len(eng.names()) != 0 {
		t.Fatalf("the run is %s on %q with %v", status, host, eng.names())
	}
	g.pass()
	var reason string
	if err := g.d.Owner.QueryRow(ctx, `SELECT queue_reason FROM workflow_runs WHERE id = $1`, run).Scan(&reason); err != nil || !strings.Contains(reason, "needs 12.0 GiB memory") {
		t.Fatalf("waits because %q (%v)", reason, err)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	g.pass()
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("with room the run is %s", status)
	}
	if got := eng.names(); len(got) != 1 || !strings.HasSuffix(got[0], "-g1-postgres") {
		t.Fatalf("services %v", got)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM run_environments WHERE run_id = $1`, run); n != 1 {
		t.Fatalf("%d environments", n)
	}
	set(12) // 10 GiB to give: less than both need, ever
	last := g.start(g.workflow("Last", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "More")
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	g.pass()
	g.deliver()
	var errText string
	if err := g.d.Owner.QueryRow(ctx, `SELECT status, error FROM workflow_runs WHERE id = $1`, last).Scan(&status, &errText); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Failed || !strings.Contains(errText, "no host has room for it with its services") {
		t.Fatalf("%s: %s", status, errText)
	}
}

// The pin is the container's own to make, once: another run's credential, a stale generation and a
// file that does not parse are refused, a second file changes nothing, and only the run's account
// reads it.
func TestRunEnvironmentRoutes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(*Config) {})
	publishTestImage(t, d, testImageDigest)
	key := keyOf(t, h, "host-a")
	var wf string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, h.Fixture.Account.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, h.Fixture.Account.ID); err != nil {
		t.Fatal(err)
	}
	post := func(path, root string, body any, want int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		hd := map[string]string{"Authorization": "Bearer " + key}
		if root != "" {
			hd[runTokenHeader] = root
		}
		rec := call(t, anon(h), http.MethodPost, path, string(b), hd)
		if rec.Code != want {
			t.Fatalf("%s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	var runs, roots [2]string
	for i := range runs {
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, h.Fixture.Account.ID, wf).Scan(&runs[i]); err != nil {
			t.Fatal(err)
		}
		roots[i], _ = post("/api/v2/runs/"+runs[i]+"/credentials", "", map[string]any{"container_id": "c", "generation": 1, "image_digest": testImageDigest}, http.StatusCreated)["token"].(string)
	}
	path, commit := "/api/v2/runs/"+runs[0]+"/environment", strings.Repeat("c", 40)
	pin := func(source string, gen int) map[string]any {
		return map[string]any{"container_id": "c", "generation": gen, "found": true, "commit": commit, "source": source}
	}
	if out := post(path+"/pinned", roots[0], map[string]any{"container_id": "c"}, http.StatusOK); out["pinned"] != false {
		t.Fatalf("a new run's %v", out)
	}
	post(path, roots[1], pin("version: 1\n", 1), http.StatusForbidden)
	post(path, "", pin("version: 1\n", 1), http.StatusUnauthorized)
	post(path, roots[0], pin("version: 1\n", 0), http.StatusConflict)
	if out := post(path, roots[0], pin("version: 1\nports: [1]\n", 1), http.StatusBadRequest); !strings.Contains(out["message"].(string), "line 2") {
		t.Fatalf("a bad file: %v", out)
	}
	post(path, roots[0], map[string]any{"container_id": "c", "generation": 1, "found": false, "commit": commit, "source": "version: 1\n"}, http.StatusBadRequest)
	for _, src := range []string{"version: 1\ncheck: first\n", "version: 1\ncheck: second\n"} {
		if out := post(path, roots[0], pin(src, 1), http.StatusOK); out["source"] != "version: 1\ncheck: first\n" || out["pinned"] != true {
			t.Fatalf("pinning %q: %v", src, out)
		}
	}
	if out := post(path+"/pinned", roots[0], map[string]any{"container_id": "c"}, http.StatusOK); out["source"] != "version: 1\ncheck: first\n" || out["commit"] != commit {
		t.Fatalf("pinned %v", out)
	}
	for _, phase := range []string{"services", "setup", "check"} {
		post("/api/v2/runs/"+runs[0]+"/container", "", map[string]any{"container_id": "c", "generation": 1, "phase": phase}, http.StatusOK)
		var state string
		if err := d.Owner.QueryRow(t.Context(), `SELECT state FROM run_liveness WHERE run_id = $1`, runs[0]).Scan(&state); err != nil || state != "starting" {
			t.Fatalf("in %s the run is %q (%v)", phase, state, err)
		}
	}
}
