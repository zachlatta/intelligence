package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The end of a schedule by the V2 run it started, end to end: the real CLI (a built binary), the
// runner's agent socket, the server's route, the scheduler and Postgres, with disposable accounts,
// hosts, clocks and repositories.

// cliDir is where cliBinary built, "" until it did. TestMain removes it.
var cliDir string

// cliBinary builds cmd/intelligence once for the package's tests.
var cliBinary = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "intelligence-cli")
	if err != nil {
		return "", err
	}
	cliDir = dir
	bin := filepath.Join(dir, "intelligence")
	build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", bin, "../../cmd/intelligence")
	// Without the heap limits the Makefile gives this test binary: they slow the compiler down.
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOGC=", "GOMEMLIMIT=")
	if out, err := build.CombinedOutput(); err != nil {
		return "", errors.New(err.Error() + ": " + string(out))
	}
	return bin, nil
})

// endRig is a V2 rig whose schedules fire on a clock the test sets.
type endRig struct {
	*v2Rig
	bin string
	mu  sync.Mutex
	at  time.Time
	wf  string
}

func newEndRig(t *testing.T) *endRig {
	t.Helper()
	bin, err := cliBinary()
	if err != nil {
		t.Fatalf("building the CLI: %v", err)
	}
	g := &endRig{v2Rig: newV2Rig(t), bin: bin, at: time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)}
	g.h.srv.schedules.Now = func() time.Time { g.mu.Lock(); defer g.mu.Unlock(); return g.at }
	g.wf = g.workflow("Watcher", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	return g
}

// slot moves the schedules' clock on an hour and fires what is due.
func (g *endRig) slot() {
	g.t.Helper()
	g.mu.Lock()
	g.at = g.at.Add(time.Hour)
	g.mu.Unlock()
	g.tick()
}

func (g *endRig) tick() {
	g.t.Helper()
	if err := g.h.srv.schedules.Tick(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

// schedule makes an hourly schedule in the owner's browser; extra is more JSON fields.
func (g *endRig) schedule(extra string) string {
	g.t.Helper()
	code, status, id := createSchedule(g.t, g.h, sameOriginFetch, `{"workflowId":"`+g.wf+`","name":"Release watch","input":"Watch for the release.","every":"1h"`+extra+`}`)
	if code != http.StatusCreated || status != "active" {
		g.t.Fatalf("schedule: %d %s", code, status)
	}
	return id
}

// up places and starts run in its container.
func (g *endRig) up(run string) string {
	g.t.Helper()
	g.pass()
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running {
		g.t.Fatalf("run %s is %s, want running", run, status)
	}
	return run
}

// fired moves to schedule id's next slot and returns the run it started, up in its container.
func (g *endRig) fired(id string) string {
	g.t.Helper()
	g.slot()
	return g.up(g.str(`SELECT run_id::text FROM workflow_schedule_firings WHERE schedule_id = $1 AND outcome = 'started' ORDER BY id DESC LIMIT 1`, id))
}

func (g *endRig) str(sql string, args ...any) string {
	g.t.Helper()
	var s string
	if err := g.d.Owner.QueryRow(g.t.Context(), sql, args...).Scan(&s); err != nil {
		g.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (g *endRig) status(id string) string {
	g.t.Helper()
	return g.str(`SELECT status FROM workflow_schedules WHERE id = $1`, id)
}

func (g *endRig) runsOf(id string) int {
	g.t.Helper()
	return countRows(g.t, g.d, `SELECT count(*) FROM workflow_runs WHERE schedule_id = $1`, id)
}

func (g *endRig) sock(run string) string {
	return filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
}

// cli runs the real CLI as an agent in run's container would: its agent socket and run id, no key.
func (g *endRig) cli(run string, args ...string) (int, string) {
	g.t.Helper()
	return g.exec([]string{"INTELLIGENCE_AGENT_SOCK=" + g.sock(run), "INTELLIGENCE_RUN_ID=" + run}, args...)
}

func (g *endRig) exec(env []string, args ...string) (int, string) {
	g.t.Helper()
	cmd := exec.CommandContext(g.t.Context(), g.bin, args...)
	cmd.Env = append([]string{"HOME=" + g.t.TempDir(), "PATH=" + os.Getenv("PATH")}, env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		g.t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), out.String()
}

// raw sends one request to run's agent socket, as any program in its container could.
func (g *endRig) raw(run, method, path, body string, header map[string]string) (int, string) {
	g.t.Helper()
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", g.sock(run))
	}}}
	req, err := http.NewRequestWithContext(g.t.Context(), method, "http://agent"+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// refused checks that the schedule and its slots are as they were, and what the audit says.
func (g *endRig) refused(what, run, id, code string) {
	g.t.Helper()
	if s := g.status(id); s != "active" {
		g.t.Fatalf("%s: the schedule is %s", what, s)
	}
	if n := countRows(g.t, g.d, `SELECT count(*) FROM workflow_schedule_end_requests WHERE run_id = $1 AND outcome = 'refused' AND code = $2`, run, code); n != 1 {
		g.t.Fatalf("%s: %d refused requests with code %s, want 1", what, n, code)
	}
}

// An agent makes a schedule whose runs may end it; the owner approves it, seeing that; its run ends
// it through its own socket; the next slot starts nothing, and the run, schedule and firing stay.
func TestV2ScheduledRunEndsItsSchedule(t *testing.T) {
	t.Parallel()
	g := newEndRig(t)
	asHost := map[string]string{"Authorization": "Bearer " + g.key}
	code, status, id := createSchedule(t, anon(g.h), asHost, `{"workflowId":"`+g.wf+`","name":"Release watch","input":"Watch for the release.","every":"1h","runsMayEnd":true}`)
	if code != http.StatusCreated || status != "pending_approval" {
		t.Fatalf("a host's schedule: %d %s", code, status)
	}
	g.slot()
	if n := g.runsOf(id); n != 0 {
		t.Fatalf("an unapproved schedule started %d runs", n)
	}
	if page := get(t, g.h, "/schedules/"+id, nil).Body.String(); !strings.Contains(page, "may end this schedule") {
		t.Error("the approval page does not say its runs may end it")
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", versionBody(shownVersion(t, g.h, id, "approve")), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	run := g.fired(id)
	input := g.str(`SELECT input FROM workflow_runs WHERE id = $1`, run)
	if !strings.Contains(input, "intelligence schedule end "+id) || strings.Contains(input, "schedule delete "+id) {
		t.Fatalf("the V2 run is told: %s", input)
	}

	if c, out := g.cli(run, "schedule", "end", id, "--why", "The release is out."); c != 0 || !strings.Contains(out, "ended schedule "+id) {
		t.Fatalf("schedule end: exit %d %s", c, out)
	}
	if s := g.status(id); s != "ended" {
		t.Fatalf("the schedule is %s", s)
	}
	if r := g.str(`SELECT end_reason FROM workflow_schedules WHERE id = $1`, id); !strings.Contains(r, run) || !strings.Contains(r, "The release is out.") {
		t.Fatalf("end reason %q", r)
	}
	// A retry (its answer was lost) changes nothing and says so.
	ended := g.str(`SELECT updated_at::text FROM workflow_schedules WHERE id = $1`, id)
	if c, out := g.cli(run, "schedule", "end", id); c != 0 || !strings.Contains(out, "already") {
		t.Fatalf("a repeated end: exit %d %s", c, out)
	}
	if again := g.str(`SELECT updated_at::text FROM workflow_schedules WHERE id = $1`, id); again != ended {
		t.Fatal("a repeated end changed the schedule")
	}

	g.slot()
	g.slot()
	if n := g.runsOf(id); n != 1 {
		t.Fatalf("%d runs after the end, want 1", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_schedule_firings WHERE schedule_id = $1`, id); n != 1 {
		t.Fatalf("%d firings, want the one that was", n)
	}
	// The run goes on to its own end.
	if s, _, _ := g.run(run); s != workflow.Running {
		t.Fatalf("the run is %s after ending its schedule", s)
	}
	orch := g.str(`SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run)
	for _, mv := range []string{`{"move":"next","summary":"watched"}`, `{"move":"done","summary":"checked"}`} {
		if c, msg := g.sockMove(run, orch, mv); c != http.StatusOK {
			t.Fatalf("%s: %d %s", mv, c, msg)
		}
	}
	if s, _, _ := g.run(run); s != workflow.Succeeded {
		t.Fatalf("the run is %s", s)
	}

	// The audit is readable with SQL and shown on the schedule's and the run's pages.
	sc, r := sqlPost(t, g.h, q("SELECT outcome, attempts, host, generation, why, schedule_id::text FROM workflow_schedule_end_requests WHERE run_id = '"+run+"'"))
	if sc != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "ended" || r.Rows[0][1] != float64(2) || r.Rows[0][2] != "host-a" ||
		r.Rows[0][4] != "The release is out." || r.Rows[0][5] != id {
		t.Fatalf("audit: %d %+v", sc, r.Rows)
	}
	if page := get(t, g.h, "/schedules/"+id, nil).Body.String(); !strings.Contains(page, "The release is out.") || !strings.Contains(page, "Asked to end it") {
		t.Error("the schedule's page does not show who ended it")
	}
	if page := get(t, g.h, "/workflow-runs/"+run, nil).Body.String(); !strings.Contains(page, "Ended its schedule") {
		t.Error("the run's page does not say it ended its schedule")
	}
}

// Saved instructions that say `schedule delete`: today's CLI ends the schedule and deletes nothing;
// an older CLI's DELETE is refused at the socket with the reason; pause is refused.
func TestV2SavedStopInstructions(t *testing.T) {
	t.Parallel()
	g := newEndRig(t)
	id := g.schedule(`,"runsMayEnd":true`)
	run := g.fired(id)

	for _, req := range [][2]string{{http.MethodDelete, ""}, {http.MethodPost, "/pause"}, {http.MethodPut, ""}, {http.MethodPost, "/resume"}, {http.MethodPost, "/run"}, {http.MethodPost, "/approve"}} {
		c, body := g.raw(run, req[0], "/api/workflow-schedules/"+id+req[1], `{}`, nil)
		if c != http.StatusForbidden || !strings.Contains(body, "intelligence schedule end") || !strings.Contains(body, "Nothing changed") {
			t.Fatalf("%s %s from the container: %d %s", req[0], req[1], c, body)
		}
	}
	if c, out := g.cli(run, "schedule", "pause", id); c == 0 || !strings.Contains(out, "schedule end") {
		t.Fatalf("pause in a container: exit %d %s", c, out)
	}
	if s := g.status(id); s != "active" {
		t.Fatalf("the schedule is %s after refused requests", s)
	}
	c, out := g.cli(run, "schedule", "delete", id)
	if c != 0 || !strings.Contains(out, "ended schedule "+id) || strings.Contains(out, "deleted schedule") {
		t.Fatalf("a saved delete: exit %d %s", c, out)
	}
	if s := g.status(id); s != "ended" {
		t.Fatalf("the schedule is %s, want ended and kept", s)
	}
	g.slot()
	if n := g.runsOf(id); n != 1 {
		t.Fatalf("%d runs after a saved delete", n)
	}
}

// Who may not end a schedule, and what each is told.
func TestV2ScheduleEndRefusals(t *testing.T) {
	t.Parallel()
	g := newEndRig(t)

	// Not allowed (the default, and every schedule from before): the run is told not to try.
	plain := g.schedule("")
	plainRun := g.fired(plain)
	if in := g.str(`SELECT input FROM workflow_runs WHERE id = $1`, plainRun); strings.Contains(in, "schedule end "+plain) || !strings.Contains(in, "has not allowed") {
		t.Fatalf("a run that may not end its schedule is told: %s", in)
	}
	if c, out := g.cli(plainRun, "schedule", "end", plain); c == 0 || !strings.Contains(out, "has not allowed") {
		t.Fatalf("not allowed: exit %d %s", c, out)
	}
	g.refused("not allowed", plainRun, plain, "not_allowed")

	// Another schedule of the account, and one that does not exist, get the same refusal.
	id := g.schedule(`,"runsMayEnd":true`)
	const nowhere = "00000000-0000-4000-8000-000000000000"
	_, other := g.cli(plainRun, "schedule", "end", id)
	_, none := g.cli(plainRun, "schedule", "end", nowhere)
	if strings.ReplaceAll(other, id, "") != strings.ReplaceAll(none, nowhere, "") || !strings.Contains(other, "only the schedule that started it") {
		t.Fatalf("another schedule: %q, none: %q", other, none)
	}
	g.refused("another schedule", plainRun, id, "other_schedule")

	// Allowing it after the run started does not reach back: the run was not started by that version.
	if rec := call(t, g.h, http.MethodPut, "/api/workflow-schedules/"+plain, `{"runsMayEnd":true}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("allow: %d %s", rec.Code, rec.Body)
	}
	if c, out := g.cli(plainRun, "schedule", "end", plain); c == 0 || !strings.Contains(out, "changed since") {
		t.Fatalf("a stale run: exit %d %s", c, out)
	}
	g.refused("changed schedule", plainRun, plain, "schedule_changed")
	if rec := call(t, g.h, http.MethodDelete, "/api/workflow-schedules/"+plain, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}

	// A run now, and a run started by hand.
	rec := call(t, g.h, http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, sameOriginFetch)
	var now struct {
		RunID string `json:"runId"`
	}
	if _ = json.Unmarshal(rec.Body.Bytes(), &now); rec.Code != http.StatusCreated {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body)
	}
	g.up(now.RunID)
	if c, out := g.cli(now.RunID, "schedule", "end", id); c == 0 {
		t.Fatalf("a run now ended the schedule: %s", out)
	}
	g.refused("run now", now.RunID, id, "manual_run")
	byHand := g.up(g.start(g.wf, "Look at something else"))
	if c, out := g.cli(byHand, "schedule", "end", id); c == 0 {
		t.Fatalf("an unrelated run ended the schedule: %s", out)
	}
	g.refused("unrelated run", byHand, id, "not_scheduled")

	// The host key alone (a V1 agent, a script) does not speak for a container's run, nor does a
	// signed-in browser, another account's host, or another run's socket.
	asHost := map[string]string{"Authorization": "Bearer " + g.key}
	body := `{"scheduleId":"` + id + `"}`
	path := "/api/workflow-runs/" + now.RunID + "/schedule/end"
	if rec := call(t, anon(g.h), http.MethodPost, path, body, asHost); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("the host key alone: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, g.h, http.MethodPost, path, body, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a browser: %d %s", rec.Code, rec.Body)
	}
	_, otherKey, _ := otherAccount(t, g.h, g.d)
	if rec := call(t, anon(g.h), http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + otherKey}); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("another account's host: %d %s", rec.Code, rec.Body)
	}
	if c, b := g.raw(byHand, http.MethodPost, path, body, nil); c != http.StatusForbidden {
		t.Fatalf("another run's socket: %d %s", c, b)
	}
	// A forged credential header does not pass the socket: the host adds the run's own.
	if c, b := g.raw(byHand, http.MethodPost, "/api/workflow-runs/"+byHand+"/schedule/end", body, map[string]string{runTokenHeader: "irt_x", runner.ContainerHeader: "ir-x"}); c != http.StatusForbidden || !strings.Contains(b, "not started by a schedule") {
		t.Fatalf("forged headers: %d %s", c, b)
	}
	if s := g.status(id); s != "active" {
		t.Fatalf("the schedule is %s after every refusal", s)
	}
}

// A replaced container's credential, and an ended run's, end nothing.
func TestV2ScheduleEndNeedsTheActiveGeneration(t *testing.T) {
	t.Parallel()
	g := newEndRig(t)
	ctx := t.Context()
	id := g.schedule(`,"runsMayEnd":true`)
	run := g.fired(id)

	// The server has the run's next container (its first host was lost, or it restarted): the first
	// one, still alive on its host, no longer speaks for the run.
	if _, err := g.d.Owner.Exec(ctx, `UPDATE run_containers SET generation = generation + 1, container_id = container_id || 'x' WHERE run_id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if c, out := g.cli(run, "schedule", "end", id); c == 0 {
		t.Fatalf("a container that is not the run's current one ended the schedule: %s", out)
	}
	g.refused("replaced container", run, id, "stale_container")
	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT account_id FROM workflow_runs WHERE id = $1`, run).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&runcreds.Store{DB: g.d.Owner}).Mint(ctx, runcreds.MintRequest{AccountID: acct, Host: "host-a",
		Owner: runcreds.Owner{RunID: run}, ContainerID: "ir-next", Generation: 1}); err != nil {
		t.Fatal(err)
	}
	if c, out := g.cli(run, "schedule", "end", id); c == 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("a revoked credential: exit %d %s", c, out)
	}
	if s := g.status(id); s != "active" {
		t.Fatalf("the schedule is %s", s)
	}
}

// V1 stays as it was: the same words in the run's input, and the host key deletes and pauses.
func TestV1ScheduleStopIsUnchanged(t *testing.T) {
	t.Parallel()
	g := newEndRig(t)
	sendReport(t, g.h, wfReport())
	wf := scheduleWorkflow(t, g.h)
	home := t.TempDir()
	keyFile := filepath.Join(home, "host.key")
	if err := os.WriteFile(keyFile, []byte(keyOf(t, g.h, "host-1")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOST_SERVER=" + g.cfg.Server, "HOST_KEY_FILE=" + keyFile}
	make1 := func() string {
		_, status, id := createSchedule(t, g.h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Price watch","input":"Check the price.\n","every":"1h"}`)
		if status != "active" {
			t.Fatalf("schedule %s", status)
		}
		return id
	}
	id := make1()
	g.slot()
	want := "Check the price.\n\n---\nScheduled run of “Price watch” (Intelligence schedule " + id + "), slot 2027-03-01T10:00:00Z. " +
		"It runs unattended on a schedule; to end the schedule, run: intelligence schedule delete " + id
	if got := g.str(`SELECT input FROM workflow_runs WHERE schedule_id = $1`, id); got != want {
		t.Fatalf("a V1 run's input:\n%s\nwant\n%s", got, want)
	}
	if c, out := g.exec(env, "schedule", "pause", id); c != 0 || g.status(id) != "paused" {
		t.Fatalf("V1 pause: exit %d %s", c, out)
	}
	if c, out := g.exec(env, "schedule", "resume", id); c != 0 || g.status(id) != "active" {
		t.Fatalf("V1 resume: exit %d %s", c, out)
	}
	if c, out := g.exec(env, "schedule", "end", id); c == 0 || !strings.Contains(out, "V2") {
		t.Fatalf("end outside a container: exit %d %s", c, out)
	}
	if c, out := g.exec(env, "schedule", "delete", id); c != 0 || !strings.Contains(out, "deleted schedule "+id+"; its runs stay") {
		t.Fatalf("V1 delete: exit %d %s", c, out)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_schedules WHERE id = $1`, id); n != 0 {
		t.Fatal("a V1 delete kept the schedule")
	}
}
