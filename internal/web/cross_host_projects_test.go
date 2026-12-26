package web

import (
	"cmp"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	linuxApp   = "/srv/dev/example/app" // host-1's folder for example/app
	macApp     = "/opt/dev/example/app" // host-2's
	otherApp   = "/srv/dev/example/other"
	sshApp     = "git" + "@" + "github.com:Example/App.git" // the same repository as httpsApp
	httpsApp   = "https://github.com/example/app"
	httpsOther = "https://github.com/example/other"
)

// crossFleet is three connected hosts on a fake clock, each with its own directory layout: host-1
// and host-2 have example/app in different folders, host-3 has only example/other. Its workflow
// works in host-1's folder, on host-1.
type crossFleet struct {
	h       http.Handler
	d       dbtest.DB
	clock   *fakeClock
	streams map[string]*rawHost
	folders map[string]map[string]string // host → directory → origin
	// worktrees are the directories of each host's worktree workspaces, and checkouts what its git
	// says a folder is (nothing, as from an older client, unless set).
	worktrees map[string][]string
	checkouts map[string]string
	lastRep   map[string]string // host → last sent report JSON + clock, so unchanged loads skip a redundant ReportFrame
	wf        string            // always works in linuxApp
	match     string            // finds its project, or is given one
}

func newCrossFleet(t *testing.T) *crossFleet {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	f := &crossFleet{h: h, d: d, clock: clock, streams: map[string]*rawHost{}, lastRep: map[string]string{}, folders: map[string]map[string]string{
		"host-1": {linuxApp: sshApp}, "host-2": {macApp: httpsApp}, "host-3": {otherApp: httpsOther}}}
	for _, host := range []string{"host-1", "host-2", "host-3"} {
		rep := f.report(host)
		f.streams[host] = sendReport(t, h, rep)
		f.lastRep[host] = f.reportKey(rep)
	}
	def := workflow.Starting
	def.Host = "host-1"
	f.match = createWorkflow(t, h, def)
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: linuxApp}
	f.wf = createWorkflow(t, h, def)
	return f
}

func (f *crossFleet) report(host string) hostclient.Report {
	rep := hostReport(host, "")
	rep.Paseo.Projects = nil
	for dir, origin := range f.folders[host] {
		rep.Paseo.Projects = append(rep.Paseo.Projects, hostclient.Project{ID: dir, Name: "project", Kind: "git", Directory: dir, OriginURL: origin, Checkout: f.checkouts[dir]})
	}
	for _, dir := range f.worktrees[host] {
		rep.Paseo.Workspaces = append(rep.Paseo.Workspaces, hostclient.Workspace{ID: "ws-" + dir, Name: "run", Kind: "worktree", Status: "running", Directory: dir, Project: "project", ProjectRoot: linuxApp})
	}
	return rep
}

func (f *crossFleet) reportKey(rep hostclient.Report) string {
	b, _ := json.Marshal(rep)
	return f.clock.Now().UTC().Format(time.RFC3339Nano) + "|" + string(b)
}

// load reports host with its folders (when changed) and its newest minute, which is also a pass of the queue.
func (f *crossFleet) load(t *testing.T, host string, cpu float64) {
	t.Helper()
	rep := f.report(host)
	if key := f.reportKey(rep); f.lastRep[host] != key {
		if ack := f.streams[host].call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		f.lastRep[host] = key
	}
	hostMinute(t, f.streams[host], f.clock.Now().Add(-time.Minute), cpu, 0.2)
}

// loads reports every host: full hosts first, so a pass never sees stale room.
func (f *crossFleet) loads(t *testing.T, one, two, three float64) {
	t.Helper()
	f.load(t, "host-1", one)
	f.load(t, "host-3", three)
	f.load(t, "host-2", two)
}

func (f *crossFleet) post(t *testing.T, body map[string]any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := call(t, f.h, http.MethodPost, "/api/workflow-runs", string(b), sameOriginFetch)
	var out struct {
		ID string `json:"id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code == http.StatusCreated {
		return rec.Code, out.ID
	}
	return rec.Code, rec.Body.String()
}

func (f *crossFleet) start(t *testing.T, body map[string]any) string {
	t.Helper()
	code, run := f.post(t, body)
	if code != http.StatusCreated {
		t.Fatalf("POST %v = %d %s", body, code, run)
	}
	return run
}

// in checks run is on host, working in dir there.
func (f *crossFleet) in(t *testing.T, run, host, dir string) {
	t.Helper()
	if h, r := runField(t, f.h, run, "host"), runField(t, f.h, run, "repo"); h != host || r != dir {
		t.Fatalf("run is on %v in %v (%v: %v), want %s in %s", h, r, runField(t, f.h, run, "status"), runField(t, f.h, run, "queue_reason"), host, dir)
	}
}

func (f *crossFleet) queued(t *testing.T, run string, want bool) {
	t.Helper()
	if s := runField(t, f.h, run, "status"); (s == "queued") != want {
		t.Fatalf("run is %v (%v), want queued %v", s, runField(t, f.h, run, "queue_reason"), want)
	}
}

// workspaceIn checks the workspace host-2 is told to make is in its own folder.
func (f *crossFleet) workspaceIn(t *testing.T, host, dir, not string) {
	t.Helper()
	c := f.streams[host].command()
	if c.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("%s got %s, want the run's workspace", host, c.Kind)
	}
	var args hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(c.Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.Cwd != dir || strings.Contains(string(c.Args), "worktree of "+not) {
		t.Fatalf("%s works in %q (%s), want %s", host, args.Cwd, c.Args, dir)
	}
}

const mappedKey = "10000000-0000-4000-8000-000000000001"

func mappedInput(more string) string {
	return "---\ncontract_ids:\n  - " + mappedKey + "\n" + more + "---\nFix it\n"
}

// mapped is a workflow on host-1 whose one route is its folder for example/app.
func (f *crossFleet) mapped(t *testing.T, tree *workflow.ProjectTreeSource) string {
	t.Helper()
	def := workflow.Starting
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectMap, TreeSource: tree,
		Routes: []workflow.ProjectRoute{{Slug: "example/app", Directory: linuxApp, Keys: []string{mappedKey}}}}
	return createWorkflow(t, f.h, def)
}

func (f *crossFleet) proposed(t *testing.T, fields map[string]string) string {
	t.Helper()
	fields["operation"], fields["summary"] = "run", "It is broken"
	body, _ := json.Marshal(fields)
	rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals", string(body), map[string]string{"Authorization": "Bearer " + keyOf(t, f.h, "host-1")})
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var p struct{ ID string }
	json.Unmarshal(rec.Body.Bytes(), &p)
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, r := sqlPost(t, f.h, q(`SELECT started_run_id::text FROM workflow_proposals WHERE id = '`+p.ID+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("proposal: %d %+v", code, r)
	}
	return r.Rows[0][0].(string)
}

// A project is one project wherever a host keeps it: every path that places a run on another host
// finds it there by its GitHub origin (an SSH and an HTTPS remote are the same one) and works in
// that host's own folder.
func TestEveryPathRunsInTheTargetHostsOwnFolder(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name  string
		place func(t *testing.T, f *crossFleet) string
	}{
		{"a new run on host auto", func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "auto"})
		}},
		{"a new run on a named host", func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-2"})
		}},
		{"a new run with a named repository", func(t *testing.T, f *crossFleet) string {
			run := f.start(t, map[string]any{"workflowId": f.match, "input": "Fix it", "host": "host-2", "repo": linuxApp})
			if r := runField(t, f.h, run, "requested_repo"); r != macApp {
				t.Fatalf("requested_repo = %v, want %s", r, macApp)
			}
			return run
		}},
		{"a new run whose first line names the repository", func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.match, "input": "Repo: " + linuxApp + "\nFix it", "host": "auto"})
		}},
		{"a mapped workflow", func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.mapped(t, nil), "input": mappedInput(""), "host": "auto"})
		}},
		{"a mapped workflow with its outline in Git", func(t *testing.T, f *crossFleet) string {
			const outline = "/srv/dev/example/outline"
			f.folders["host-1"][outline] = "https://github.com/example/outline"
			f.folders["host-2"]["/opt/dev/example/outline"] = "https://github.com/example/outline"
			f.loads(t, 97, 5, 1)
			wf := f.mapped(t, &workflow.ProjectTreeSource{Directory: outline, Path: "outline.md"})
			type answer struct {
				code int
				run  string
			}
			started := make(chan answer, 1)
			go func() {
				code, run := f.post(t, map[string]any{"workflowId": wf, "host": "host-2",
					"input": mappedInput("outline_commit_sha: " + strings.Repeat("a", 40) + "\ncontract_tree:\n  - id: " + mappedKey + "\n")})
				started <- answer{code, run}
			}()
			c := f.streams["host-2"].command()
			var args hostclient.ReadGitFileArgs
			if err := json.Unmarshal(c.Args, &args); err != nil || c.Kind != hostclient.ReadGitFileKind || args.Directory != "/opt/dev/example/outline" {
				t.Fatalf("host-2 got %s %s, want a read of its own outline folder", c.Kind, c.Args)
			}
			res, _ := json.Marshal(hostclient.CommandResult{Content: "# Outline\n\n- App <!-- id:" + mappedKey + " -->\n"})
			if ack := f.streams["host-2"].call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: res}}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			a := <-started
			if a.code != http.StatusCreated {
				t.Fatalf("mapped run = %d %s", a.code, a.run)
			}
			return a.run
		}},
		{"a proposed run", func(t *testing.T, f *crossFleet) string {
			return f.proposed(t, map[string]string{"workflowId": f.match, "input": "Fix it", "host": "host-2", "repo": linuxApp})
		}},
		{"re-placed from the queue", func(t *testing.T, f *crossFleet) string {
			f.load(t, "host-2", 97)
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "auto"})
			f.queued(t, run, true)
			f.in(t, run, "host-1", linuxApp)
			f.load(t, "host-2", 5)
			return run
		}},
		{"moved by hand", func(t *testing.T, f *crossFleet) string {
			f.load(t, "host-2", 97)
			run := f.start(t, map[string]any{"workflowId": f.match, "input": "Fix it", "repo": linuxApp})
			if code, body := moveHost(t, f.h, run, "host-2"); code != http.StatusOK {
				t.Fatalf("move = %d %s", code, body)
			}
			f.in(t, run, "host-2", macApp)
			if r := runField(t, f.h, run, "requested_repo"); r != macApp {
				t.Fatalf("requested_repo = %v, want %s", r, macApp)
			}
			f.load(t, "host-2", 5)
			return run
		}},
		{"released from its dependencies", func(t *testing.T, f *crossFleet) string {
			up := f.start(t, map[string]any{"workflowId": f.wf, "input": "First"})
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-2", "dependsOn": []string{up}, "dependencyCondition": "on_any_finish"})
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+up+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
			}
			f.load(t, "host-2", 5)
			return run
		}},
		{"released on host auto, with its repository named", func(t *testing.T, f *crossFleet) string {
			up := f.start(t, map[string]any{"workflowId": f.wf, "input": "First"})
			run := f.start(t, map[string]any{"workflowId": f.match, "input": "Fix it", "host": "auto", "repo": linuxApp, "dependsOn": []string{up}, "dependencyCondition": "on_any_finish"})
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+up+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
			}
			f.load(t, "host-1", 97)
			f.load(t, "host-2", 5)
			return run
		}},
		{"a retry of a failed run", func(t *testing.T, f *crossFleet) string {
			first := f.start(t, map[string]any{"workflowId": f.match, "input": "Fix it", "host": "host-2", "repo": linuxApp})
			f.workspaceIn(t, "host-2", macApp, linuxApp)
			ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'failed', finished_at = now(), pending_command = NULL WHERE id = $1`, first)
			rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+first+"/retry", `{}`, sameOriginFetch)
			if rec.Code != http.StatusCreated {
				t.Fatalf("retry = %d %s", rec.Code, rec.Body)
			}
			code, r := sqlPost(t, f.h, q(`SELECT id::text FROM workflow_runs WHERE id <> '`+first+`'`))
			if code != http.StatusOK || len(r.Rows) != 1 {
				t.Fatalf("retry run: %d %+v", code, r)
			}
			return r.Rows[0][0].(string)
		}},
	} {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.loads(t, 97, 5, 1) // host-1 is full; host-3 is idle, but has another project
			run := p.place(t, f)
			f.in(t, run, "host-2", macApp)
			f.queued(t, run, false)
			f.workspaceIn(t, "host-2", macApp, linuxApp)
		})
	}
}

// A start retry whose host went away runs in the other host's own folder.
func TestAnAwayRetryRunsInTheOtherHostsOwnFolder(t *testing.T) {
	t.Parallel()
	f := newAwayFleet(t, "", "host-a")
	folders := map[string]string{"host-a": "/w/app", "host-b": macApp}
	for host, dir := range folders {
		rep := f.reports[host]
		rep.Paseo.Projects = []hostclient.Project{{ID: dir, Name: "app", Kind: "git", Directory: dir, OriginURL: httpsApp}}
		f.reports[host] = rep
		f.report(t, host)
	}
	run := startRun(t, f.h, f.wf, "Fix the login page")
	due := f.dropA(t, run)
	f.tick(t, due.Add(workflow.StartReplaceGrace+2*time.Minute))
	if h, r := runField(t, f.h, run, "host"), runField(t, f.h, run, "repo"); h != "host-b" || r != macApp {
		t.Fatalf("retry is on %v in %v, want host-b in %s", h, r, macApp)
	}
}

// A start retry leaves its away host as any run does: not when someone named the host, though it is
// the workflow's own, and still when the queue had moved the run there.
func TestAnAwayRetryLeavesOnlyAHostNobodyNamed(t *testing.T) {
	t.Parallel()
	t.Run("named", func(t *testing.T) {
		t.Parallel()
		f := newAwayFleet(t, "/w/app", "host-a")
		code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "host-a")
		if code != http.StatusCreated {
			t.Fatalf("start = %d %s", code, run)
		}
		f.stays(t, run, f.dropA(t, run))
	})
	t.Run("moved there by the queue", func(t *testing.T) {
		t.Parallel()
		f := newAwayFleet(t, "/w/app", "host-a")
		run := startRun(t, f.h, f.wf, "Fix the login page")
		ownerExec(t, f.d, `UPDATE workflow_runs SET host_chosen = true WHERE id = $1`, run)
		due := f.dropA(t, run)
		f.tick(t, due.Add(workflow.StartReplaceGrace+2*time.Minute))
		if h, _ := runHost(t, f.h, run); h != "host-b" {
			t.Fatalf("run is on %s, want host-b", h)
		}
	})
}

// Nothing is guessed. A host with two folders of the origin, or a project with no known origin, or
// one kept at the same path as a different project, matches by the exact path alone, on every path.
func TestAnUnclearProjectMatchesOnlyByItsExactPath(t *testing.T) {
	t.Parallel()
	const copyApp = "/opt/dev/example/app-copy"
	for _, tc := range []struct {
		name     string
		one, two map[string]string // host-1's and host-2's folders, when not the usual ones
		want     string            // host-2's folder, or "" when it may not take the run
	}{
		{"two folders of the origin", nil, map[string]string{macApp: httpsApp, copyApp: sshApp}, ""},
		{"two folders, one at the exact path", nil, map[string]string{linuxApp: httpsApp, copyApp: sshApp}, linuxApp},
		{"two folders on the run's own host", map[string]string{linuxApp: sshApp, "/srv/dev/example/app-copy": sshApp}, nil, ""},
		{"no origin", map[string]string{linuxApp: ""}, nil, ""},
		{"no origin, at the exact path", map[string]string{linuxApp: ""}, map[string]string{linuxApp: ""}, linuxApp},
		{"an origin that is not on GitHub", map[string]string{linuxApp: "https://git.example.com/example/app"},
			map[string]string{macApp: "https://git.example.com/example/app"}, ""},
		{"another project at the same path", nil, map[string]string{linuxApp: httpsOther}, ""},
		{"another project at the same path, and this one elsewhere", nil, map[string]string{linuxApp: httpsOther, macApp: httpsApp}, macApp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			if tc.one != nil {
				f.folders["host-1"] = tc.one
			}
			if tc.two != nil {
				f.folders["host-2"] = tc.two
			}
			f.loads(t, 97, 97, 97)
			auto := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "auto"})
			f.clock.Add(time.Second) // first in line
			unnamed := f.start(t, map[string]any{"workflowId": f.match, "input": "Fix it", "repo": linuxApp})
			f.clock.Add(time.Second)
			byHand := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			code, body := moveHost(t, f.h, byHand, "host-2")
			named, namedBody := f.post(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-2"})
			if tc.want == "" {
				if code != http.StatusBadRequest || !strings.Contains(body, linuxApp) {
					t.Errorf("move by hand = %d %s, want 400 naming %s", code, body, linuxApp)
				}
				if named != http.StatusBadRequest || !strings.Contains(namedBody, linuxApp) {
					t.Errorf("new run on host-2 = %d %s, want 400 naming %s", named, namedBody, linuxApp)
				}
			} else if code != http.StatusOK || named != http.StatusCreated {
				t.Fatalf("move by hand = %d %s, new run on host-2 = %d %s", code, body, named, namedBody)
			}
			if tc.want == "" {
				f.clock.Add(time.Minute)
				f.loads(t, 97, 5, 1)
				for _, run := range []string{auto, unnamed, byHand} {
					f.in(t, run, "host-1", linuxApp)
					f.queued(t, run, true)
				}
				return
			}
			f.in(t, byHand, "host-2", tc.want)
			f.in(t, namedBody, "host-2", tc.want)
			for i, run := range []string{byHand, namedBody, auto, unnamed} {
				if i > 1 { // alone with host-2's room
					f.clock.Add(time.Minute)
					f.loads(t, 97, 5, 1)
					f.in(t, run, "host-2", tc.want)
				}
				if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
					t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
				}
			}
		})
	}
}

const (
	runTree     = "/srv/worktrees/example/run-1" // a run's worktree of host-1's linuxApp
	scratchTree = runTree + "/scratch/measure"   // a folder in it, which Paseo lists as a project of its own
)

// A worktree, or a folder inside one, is not another copy of the project: a run nobody pinned still
// leaves its full host at the next pass of the queue. The host's git says what a folder is; of an
// older client, which says nothing, the worktrees among its workspaces do.
func TestAFolderInsideARunsWorktreeDoesNotKeepRunsOnAFullHost(t *testing.T) {
	t.Parallel()
	const elsewhere = "/mnt/elsewhere/app-hotfix" // a worktree someone made by hand
	for name, tc := range map[string]struct {
		host      string // that reports the folder
		dir       string
		checkouts map[string]string
		worktrees []string
	}{
		"a folder in a worktree, from an older client":       {"host-1", scratchTree, nil, []string{runTree}},
		"a folder in a worktree":                             {"host-1", scratchTree, map[string]string{linuxApp: hostclient.CheckoutOwn, scratchTree: hostclient.CheckoutWorktree}, nil},
		"a folder in a worktree on the other host":           {"host-2", scratchTree, map[string]string{macApp: hostclient.CheckoutOwn, scratchTree: hostclient.CheckoutWorktree}, nil},
		"a folder in a worktree there, from an older client": {"host-2", scratchTree, nil, []string{runTree}},
		"a worktree elsewhere on the disk":                   {"host-1", elsewhere, map[string]string{elsewhere: hostclient.CheckoutWorktree}, nil},
		"a worktree elsewhere, from an older client":         {"host-1", elsewhere, nil, []string{elsewhere}},
		"a folder inside the clone":                          {"host-1", linuxApp + "/docs", map[string]string{linuxApp + "/docs": hostclient.CheckoutInside}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.folders[tc.host][tc.dir] = sshApp
			f.checkouts, f.worktrees = tc.checkouts, map[string][]string{tc.host: tc.worktrees}
			f.loads(t, 97, 97, 1)
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			f.queued(t, run, true)
			f.load(t, "host-2", 5)
			f.in(t, run, "host-2", macApp)
			f.queued(t, run, false)
		})
	}
}

// Two real clones of a repository on one host are never guessed between, whatever its worktrees: the
// run waits, and its reason names both folders and the host that could have taken it. A run whose
// host someone named waits for that host alone, so it says nothing of the others.
func TestARunSaysWhichFoldersKeepItFromAFreeHost(t *testing.T) {
	t.Parallel()
	const copyApp, copyMac = "/srv/dev/example/app-copy", "/opt/dev/example/app-copy"
	reason := func(t *testing.T, f *crossFleet, run string) string {
		t.Helper()
		s, _ := runField(t, f.h, run, "queue_reason").(string)
		return s
	}
	for name, tc := range map[string]struct {
		host, dir string
		checkout  string
		want      string
	}{
		"two clones on its own host":                       {"host-1", copyApp, hostclient.CheckoutOwn, "example/app is in 2 folders on host-1 (" + linuxApp + ", " + copyApp + ")"},
		"two clones on its own host, from an older client": {"host-1", copyApp, "", "example/app is in 2 folders on host-1 (" + linuxApp + ", " + copyApp + ")"},
		"two clones on the other host":                     {"host-2", copyMac, hostclient.CheckoutOwn, "example/app is in 2 folders on host-2 (" + macApp + ", " + copyMac + ")"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.folders[tc.host][tc.dir] = sshApp
			f.folders["host-1"][scratchTree] = sshApp
			f.checkouts = map[string]string{tc.dir: tc.checkout, scratchTree: hostclient.CheckoutWorktree}
			f.loads(t, 97, 97, 1)
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			f.clock.Add(time.Second)
			auto := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "auto"})
			f.clock.Add(time.Second)
			named := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-1"})
			f.loads(t, 97, 5, 1)
			for _, id := range []string{run, auto} {
				f.in(t, id, "host-1", linuxApp)
				f.queued(t, id, true)
				got := reason(t, f, id)
				if !strings.HasPrefix(got, "host-1 is near capacity") || !strings.Contains(got, "; host-2 cannot take it: which folder is its project is unclear, as "+tc.want) {
					t.Errorf("queue_reason = %q, want host-1's load, then %q", got, tc.want)
				}
				if strings.Contains(got, scratchTree) || strings.Contains(got, "host-3") {
					t.Errorf("queue_reason = %q names a folder or a host that is not in question", got)
				}
			}
			if got := reason(t, f, named); strings.Contains(got, "cannot take it") {
				t.Errorf("named for host-1: queue_reason = %q", got)
			}
			page := call(t, f.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
			if !strings.Contains(page, "host-2 cannot take it") || !strings.Contains(page, tc.dir) {
				t.Errorf("the run's page does not say why it stays")
			}
			// Once the folders are clear, it says no more and goes.
			delete(f.folders[tc.host], tc.dir)
			f.loads(t, 97, 5, 1)
			f.in(t, run, "host-2", macApp)
		})
	}
	// A host the queue would not send it to is not named: a laptop, or one whose stream is gone.
	t.Run("a laptop", func(t *testing.T) {
		t.Parallel()
		f := newCrossFleet(t)
		f.folders["host-1"][copyApp] = sshApp
		ownerExec(t, f.d, `UPDATE hosts SET intermittent = true WHERE name = 'host-2'`)
		f.loads(t, 97, 97, 1)
		run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
		f.loads(t, 97, 5, 1)
		if got := reason(t, f, run); got == "" || strings.Contains(got, "cannot take it") {
			t.Errorf("queue_reason = %q", got)
		}
	})
}

// Nobody named a machine for these runs, so each leaves its full host for one with room at the next
// pass of the queue, however it was made.
func TestARunNobodyPinnedLeavesAFullHostAtOnce(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(t *testing.T, f *crossFleet) string{
		"a task": func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
		},
		"an approved proposal": func(t *testing.T, f *crossFleet) string {
			return f.proposed(t, map[string]string{"workflowId": f.wf, "input": "Fix it"})
		},
		"a schedule": func(t *testing.T, f *crossFleet) string {
			code, status, id := createSchedule(t, f.h, sameOriginFetch, `{"workflowId":"`+f.wf+`","name":"Watering check","input":"Check it.","cron":"0 2 * * *","overlap":"allow"}`)
			if code != http.StatusCreated {
				t.Fatalf("create schedule = %d %s", code, status)
			}
			return runScheduleNowAPI(t, f.h, id)
		},
		"a bot": func(t *testing.T, f *crossFleet) string {
			_, turn, _ := setupBotWithSession(t, f.h, keyOf(t, f.h, "host-1"), "gardener", "Gardener", f.wf, []string{"launch"}, "1h")
			return launchBotRun(t, f.h, keyOf(t, f.h, "host-1"), turn, f.wf, "Fix it", "one")
		},
		"a dependent run": func(t *testing.T, f *crossFleet) string {
			up := f.start(t, map[string]any{"workflowId": f.wf, "input": "First", "host": "host-1"})
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Then this", "dependsOn": []string{up}, "dependencyCondition": "on_any_finish"})
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+up+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
			}
			return run
		},
		"a retry of a run that had overflowed": func(t *testing.T, f *crossFleet) string {
			first := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			f.load(t, "host-2", 5)
			f.in(t, first, "host-2", macApp)
			ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'failed', finished_at = now(), pending_command = NULL WHERE id = $1`, first)
			f.folders["host-3"] = map[string]string{otherApp: httpsApp}
			f.loads(t, 97, 97, 97)
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+first+"/retry", `{}`, sameOriginFetch); rec.Code != http.StatusCreated {
				t.Fatalf("retry = %d %s", rec.Code, rec.Body)
			}
			code, r := sqlPost(t, f.h, q(`SELECT id::text FROM workflow_runs WHERE id <> '`+first+`'`))
			if code != http.StatusOK || len(r.Rows) != 1 {
				t.Fatalf("retry run: %d %+v", code, r)
			}
			run := r.Rows[0][0].(string)
			f.in(t, run, "host-2", macApp) // where the first ran, but not pinned there
			f.queued(t, run, true)
			f.load(t, "host-3", 5)
			f.in(t, run, "host-3", otherApp)
			return ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.loads(t, 97, 97, 1)
			run := start(t, f)
			if run == "" {
				return
			}
			if named := runField(t, f.h, run, "host_named"); named != false {
				t.Fatalf("host_named = %v, want false", named)
			}
			f.load(t, "host-2", 5) // the same minute: nothing waited
			f.in(t, run, "host-2", macApp)
			f.queued(t, run, false)
			if runField(t, f.h, run, "replaced_at") != nil {
				t.Fatal("an overflow counted as the one re-placement after a long wait")
			}
		})
	}
}

// A host someone named is respected: the run waits there however long, whatever room others have,
// even when the name is the workflow's own host.
func TestARunOnANamedHostNeverLeavesIt(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(t *testing.T, f *crossFleet) string{
		"a task": func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-1"})
		},
		"an approved proposal": func(t *testing.T, f *crossFleet) string {
			return f.proposed(t, map[string]string{"workflowId": f.wf, "input": "Fix it", "host": "host-1"})
		},
		"a schedule": func(t *testing.T, f *crossFleet) string {
			code, status, id := createSchedule(t, f.h, sameOriginFetch, `{"workflowId":"`+f.wf+`","name":"Watering check","input":"Check it.","host":"host-1","cron":"0 2 * * *","overlap":"allow"}`)
			if code != http.StatusCreated {
				t.Fatalf("create schedule = %d %s", code, status)
			}
			return runScheduleNowAPI(t, f.h, id)
		},
		"a retry": func(t *testing.T, f *crossFleet) string {
			first := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-1"})
			ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'failed', finished_at = now() WHERE id = $1`, first)
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+first+"/retry", `{}`, sameOriginFetch); rec.Code != http.StatusCreated {
				t.Fatalf("retry = %d %s", rec.Code, rec.Body)
			}
			code, r := sqlPost(t, f.h, q(`SELECT id::text FROM workflow_runs WHERE id <> '`+first+`'`))
			if code != http.StatusOK || len(r.Rows) != 1 {
				t.Fatalf("retry run: %d %+v", code, r)
			}
			return r.Rows[0][0].(string)
		},
		"moved there by hand": func(t *testing.T, f *crossFleet) string {
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			for _, host := range []string{"host-2", "host-1"} {
				if code, body := moveHost(t, f.h, run, host); code != http.StatusOK {
					t.Fatalf("move to %s = %d %s", host, code, body)
				}
			}
			return run
		},
		"kept there by hand": func(t *testing.T, f *crossFleet) string {
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			if code, body := moveHost(t, f.h, run, "host-1"); code != http.StatusOK {
				t.Fatalf("keep on host-1 = %d %s", code, body)
			}
			if code, body := moveHost(t, f.h, run, "host-1"); code != http.StatusConflict {
				t.Fatalf("keep on host-1 again = %d %s, want 409", code, body)
			}
			return run
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.loads(t, 97, 97, 1)
			run := start(t, f)
			if named := runField(t, f.h, run, "host_named"); named != true {
				t.Fatalf("host_named = %v, want true", named)
			}
			f.loads(t, 97, 5, 1)
			f.in(t, run, "host-1", linuxApp)
			f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
			f.loads(t, 97, 5, 1)
			f.in(t, run, "host-1", linuxApp)
			f.queued(t, run, true)
		})
	}
}

// A run the server's previous version made says nothing about who chose its host, so it keeps that
// version's rule: it leaves after the long wait, once, and not before.
func TestARunFromBeforeKeepsTheLongWait(t *testing.T) {
	t.Parallel()
	f := newCrossFleet(t)
	f.loads(t, 97, 97, 1)
	run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
	ownerExec(t, f.d, `UPDATE workflow_runs SET host_named = NULL WHERE id = $1`, run)
	f.loads(t, 97, 5, 1)
	f.in(t, run, "host-1", linuxApp)
	f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
	f.loads(t, 97, 5, 1)
	f.in(t, run, "host-2", macApp)
	if runField(t, f.h, run, "replaced_at") == nil {
		t.Fatal("no replaced_at")
	}
}

// Overflow asks each host's own admission check: what a host keeps free for someone using it is
// never lent to an overflowing run, and neither a run that has started nor one that came back to the
// queue between its steps moves.
func TestOverflowRespectsAHostsReserveAndStartedRuns(t *testing.T) {
	t.Parallel()
	f := newCrossFleet(t)
	f.loads(t, 97, 97, 1)
	run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
	answered := f.start(t, map[string]any{"workflowId": f.wf, "input": "Answered"})
	ownerExec(t, f.d, `UPDATE workflow_runs SET workspace_id = 'w-1', orchestrator_id = 'o-1', launched_at = now(), resume_queued_at = now(), resume_prompt = 'go on' WHERE id = $1`, answered)
	returned := f.start(t, map[string]any{"workflowId": f.wf, "input": "Returned"})
	ownerExec(t, f.d, `UPDATE workflow_runs SET step = 1, branch = 'wf-returned' WHERE id = $1`, returned)
	ownerExec(t, f.d, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind)
		SELECT id, account_id, now(), 'devbox-1', host, 'reschedule' FROM workflow_runs WHERE id = $1`, returned)
	if rec := call(t, f.h, http.MethodPut, "/api/hosts/host-2/admission", `{"reservedMemoryBytes":96636764160,"note":"someone is using it"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission = %d %s", rec.Code, rec.Body)
	}
	f.load(t, "host-2", 5) // 80 GiB free of 100, 90 reserved
	f.in(t, run, "host-1", linuxApp)
	if rec := call(t, f.h, http.MethodDelete, "/api/hosts/host-2/admission", "", sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("DELETE admission = %d %s", rec.Code, rec.Body)
	}
	f.load(t, "host-2", 5)
	f.in(t, run, "host-2", macApp)
	f.in(t, answered, "host-1", linuxApp)
	f.in(t, returned, "host-1", linuxApp)

	// Started on host-2: it stays when host-2 fills and host-1 empties.
	f.load(t, "host-2", 97)
	f.load(t, "host-1", 5)
	f.in(t, run, "host-2", macApp)
}

// Only the account's owner, signed in, moves a run by hand.
func TestOnlyTheOwnerMovesARunByHandAcrossFolders(t *testing.T) {
	t.Parallel()
	f := newCrossFleet(t)
	f.loads(t, 97, 97, 97)
	run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
	_, token := issueAgentTokenGranting(t, f.h, keyOf(t, f.h, "host-1"), `{"scope":"workflow","scopeValue":"`+f.wf+`","actions":["launch"]}`, `{"actions":["launch"]}`)
	for who, header := range map[string]map[string]string{"nobody": sameOriginFetch, "a host": {"Authorization": "Bearer " + keyOf(t, f.h, "host-1")}, "an agent": tokenJSON(token)} {
		if rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-runs/"+run+"/host", `{"host":"host-2"}`, header); rec.Code < 300 {
			t.Errorf("%s moved the run: %d %s", who, rec.Code, rec.Body)
		}
	}
	f.in(t, run, "host-1", linuxApp)
}

// A schedule that existed before overflow is pinned to its workflow's host by the upgrade: its runs
// wait there. Clearing the host on its page sets it free, as one made later without a host is.
func TestAPinnedScheduleStaysUntilItsHostIsCleared(t *testing.T) {
	t.Parallel()
	f := newCrossFleet(t)
	f.loads(t, 97, 97, 97)
	code, status, id := createSchedule(t, f.h, sameOriginFetch, `{"workflowId":"`+f.wf+`","name":"Watering check","input":"Check it.","cron":"0 2 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d %s", code, status)
	}
	pin, err := os.ReadFile("../db/migrations/20261224T1140_pin_existing_schedules_host.sql")
	if err != nil {
		t.Fatal(err)
	}
	ownerExec(t, f.d, string(pin))
	pinned := runScheduleNowAPI(t, f.h, id)
	f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
	f.loads(t, 97, 5, 97)
	f.in(t, pinned, "host-1", linuxApp)
	f.queued(t, pinned, true)

	page := get(t, f.h, "/schedules/"+id, nil).Body.String()
	if !strings.Contains(page, `<option value="host-1" selected>`) {
		t.Error("the schedule's page does not show the host it is pinned to")
	}
	if rec := call(t, f.h, http.MethodPut, "/api/workflow-schedules/"+id, `{"host":""}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("clear the host = %d %s", rec.Code, rec.Body)
	}
	f.loads(t, 97, 97, 97)
	free := runScheduleNowAPI(t, f.h, id)
	f.loads(t, 97, 5, 97)
	f.in(t, free, "host-2", macApp)
	f.in(t, pinned, "host-1", linuxApp)
}

// A "Repo:" line is the workflow's own machine's path. A run nobody named a machine for, released onto
// another, works in that one's folder of the same repository, not in another repository at the same path.
func TestAReleasedRunNeverWorksInAnotherRepositoryAtTheSamePath(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"", "auto"} {
		t.Run("host "+cmp.Or(host, "not named"), func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.folders["host-2"] = map[string]string{linuxApp: httpsOther, macApp: httpsApp}
			f.loads(t, 97, 97, 97)
			up := f.start(t, map[string]any{"workflowId": f.wf, "input": "First", "host": "host-1"})
			f.queued(t, up, true)
			run := startDependent(t, f.h, f.match, "Repo: "+linuxApp+"\n\nFix it", host, "", up)
			f.loads(t, 97, 5, 97)
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+up+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
			}
			if h, repo := runField(t, f.h, run, "host"), runField(t, f.h, run, "repo"); h != "host-2" || repo != macApp {
				t.Errorf("it works on %v in %v, want host-2 and %s", h, repo, macApp)
			}
		})
	}
}
