package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// launchFleet is three connected hosts with one repository: host-a and host-c have it in /w/app, host-b
// in /opt/app. Its workflow works in /w/app on host-a. host-b is idle; host-a and host-c are full.
type launchFleet struct {
	*placementFleet
	wf string
}

func newLaunchFleet(t *testing.T) *launchFleet {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	f := &launchFleet{placementFleet: &placementFleet{h: h, d: d, clock: clock, streams: map[string]*rawHost{},
		roots: map[string]string{"host-a": "/w/app", "host-b": "/opt/app", "host-c": "/w/app"}}}
	for host, dir := range f.roots {
		rep := hostReport(host, dir)
		rep.Paseo.Projects = []hostclient.Project{{ID: dir, Name: "app", Kind: "git", Directory: dir, OriginURL: "https://github.com/example/app.git"}}
		f.streams[host] = sendReport(t, h, rep)
		hostMinute(t, f.streams[host], clock.Now().Add(-time.Minute), full.cpu, full.mem)
	}
	f.idle(t, "host-b")
	f.wf = f.onHost(t, "host-a")
	return f
}

func (f *launchFleet) idle(t *testing.T, host string) {
	t.Helper()
	ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = 5, mem_available_min = mem_total * 0.9 WHERE host = $1`, host)
}

// token is an agent's token to launch the workflow, only in repos when there are any.
func (f *launchFleet) token(t *testing.T, repos ...string) (id, token string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"scope": "workflow", "scopeValue": f.wf, "actions": []string{"launch"}, "launchRepos": repos})
	if err != nil {
		t.Fatal(err)
	}
	return issueAgentToken(t, f.h, keyOf(t, f.h, "host-a"), string(body))
}

func (f *launchFleet) launch(t *testing.T, token string) (code int, run, body string) {
	t.Helper()
	rec := call(t, anon(f.h), http.MethodPost, "/api/agent-token/workflows/"+f.wf+"/runs", `{"input":"Fix it"}`, launchJSON(token, "launch-key-000001"))
	var out struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.RunID, rec.Body.String()
}

// launched is a launch that must succeed, on host in dir, counted as one use of the token.
func (f *launchFleet) launched(t *testing.T, id, token, host, dir string, queued bool) {
	t.Helper()
	code, run, body := f.launch(t, token)
	if code != http.StatusCreated {
		t.Fatalf("launch = %d %s, want a run on %s", code, body, host)
	}
	f.on(t, run, host, queued)
	if got := runField(t, f.h, run, "repo"); got != dir {
		t.Errorf("run works in %v, want %s", got, dir)
	}
	f.uses(t, id, 1, 1)
}

// uses checks the token's use count, and how many uses of it are recorded as allowed.
func (f *launchFleet) uses(t *testing.T, id string, count, allowed int) {
	t.Helper()
	got := oneRow(t, f.h, `SELECT use_count, (SELECT count(*) FROM audit u WHERE u.action = 'grant.use' AND u.grant_id = t.id AND u.result = 'done')
		FROM agent_approval_tokens t WHERE id = '`+id+`'`)
	if fmt.Sprint(got) != fmt.Sprint([]any{count, allowed}) {
		t.Errorf("use count and allowed uses = %v, want %d and %d", got, count, allowed)
	}
}

// A token that launches only in /w/app does not have its run placed on a machine that keeps the same
// repository in another folder, to be refused there: the run waits for its workflow's own.
func TestALaunchLimitedToAFolderWaitsForItsOwnMachine(t *testing.T) {
	t.Parallel()
	f := newLaunchFleet(t)
	id, token := f.token(t, "/w/app")
	f.launched(t, id, token, "host-a", "/w/app", true)
}

// Another machine with the repository in the listed folder takes it, though host-b has more room.
func TestALaunchLimitedToAFolderGoesToAnotherMachineWithIt(t *testing.T) {
	t.Parallel()
	f := newLaunchFleet(t)
	ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = 40, mem_available_min = mem_total * 0.6 WHERE host = 'host-c'`)
	id, token := f.token(t, "/w/app")
	f.launched(t, id, token, "host-c", "/w/app", false)
}

// One that launches only in the other machine's folder waits there: on its workflow's own it would be refused.
func TestALaunchLimitedToAnotherMachinesFolderWaitsThere(t *testing.T) {
	t.Parallel()
	f := newLaunchFleet(t)
	ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = $1, mem_available_min = mem_total * 0.5 WHERE host = 'host-b'`, full.cpu)
	id, token := f.token(t, "/opt/app")
	f.launched(t, id, token, "host-b", "/opt/app", true)
}

// Listing the repository by name as well changes nothing: a run on a host is checked by its folder.
func TestALaunchLimitedToAFolderAndItsRepositoryWaitsToo(t *testing.T) {
	t.Parallel()
	f := newLaunchFleet(t)
	id, token := f.token(t, "/w/app", "github.com/example/app")
	f.launched(t, id, token, "host-a", "/w/app", true)
}

// Without a limit on its repositories, an agent's launch goes where there is most room, as a person's does.
func TestALaunchWithoutARepositoryLimitGoesWhereThereIsRoom(t *testing.T) {
	t.Parallel()
	t.Run("an agent's", func(t *testing.T) {
		t.Parallel()
		f := newLaunchFleet(t)
		id, token := f.token(t)
		f.launched(t, id, token, "host-b", "/opt/app", false)
	})
	t.Run("a person's", func(t *testing.T) {
		t.Parallel()
		f := newLaunchFleet(t)
		f.on(t, startRun(t, f.h, f.wf, "Fix it"), "host-b", false)
	})
}

// A repository the token does not list is refused as before, whatever machine has room.
func TestALaunchOutsideItsRepositoriesIsStillRefused(t *testing.T) {
	t.Parallel()
	f := newLaunchFleet(t)
	id, token := f.token(t, "/w/other")
	code, _, body := f.launch(t, token)
	if code != http.StatusForbidden || !strings.Contains(body, "launches only in /w/other") {
		t.Errorf("launch = %d %s, want it refused", code, body)
	}
	if n := oneRow(t, f.h, `SELECT count(*) FROM workflow_runs`)[0]; fmt.Sprint(n) != "0" {
		t.Errorf("%v runs were made", n)
	}
	f.uses(t, id, 0, 0)
}
