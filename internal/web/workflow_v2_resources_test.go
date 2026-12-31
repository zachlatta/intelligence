package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// booked is what the pool scheduler booked for run: CPUs|memory bytes|disk bytes.
func (g *v2Rig) booked(run string) string {
	g.t.Helper()
	var s string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT concat_ws('|', req_cpus, req_mem, req_disk) FROM run_placements WHERE run_id = $1`, run).Scan(&s); err != nil {
		g.t.Fatal(err)
	}
	return s
}

// createSizes checks every container asked for run, one per want generation, has cpus and memoryMB.
func (g *v2Rig) createSizes(run string, want int, cpus float64, memoryMB int) {
	g.t.Helper()
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT args FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1
		ORDER BY (args->>'generation')::int`, run)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var raw json.RawMessage
		var a hostclient.RunContainerCreateArgs
		if err := rows.Scan(&raw); err != nil {
			g.t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			g.t.Fatal(err)
		}
		if a.Generation != n || a.CPUs != cpus || a.MemoryMB != memoryMB {
			g.t.Errorf("container %d: generation %d with %v CPUs and %d MB, want %v and %d", n, a.Generation, a.CPUs, a.MemoryMB, cpus, memoryMB)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		g.t.Fatal(err)
	}
	if n != want {
		g.t.Fatalf("%d containers asked for, want %d", n, want)
	}
}

func v2Sized(p workflow.Project, r *workflow.ContainerResources) workflow.Definition {
	d := v2Definition(p)
	d.Resources = r
	return d
}

// A V2 workflow's resources are what its runs book and what their containers are capped at, also
// in the new container its project finder's choice starts.
func TestV2ResourcesReachTheContainerAndSurviveTheFinder(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Heavy build", v2Sized(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."},
		&workflow.ContainerResources{CPUs: 2.5, MemoryMB: 6144, DiskGB: 30}))
	run := g.start(wf, "Build it")
	if got := g.booked(run); got != "2.5|6442450944|32212254720" {
		t.Fatalf("booked %s", got)
	}
	g.pass()
	g.deliver()
	g.createSizes(run, 1, 2.5, 6144)
	g.move(run, `{"move":"project","directory":"`+g.repo+`"}`)
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("after the project: %s", status)
	}
	g.createSizes(run, 2, 2.5, 6144)
	g.eng.Mu.Lock()
	defer g.eng.Mu.Unlock()
	if len(g.eng.Specs) == 0 {
		t.Fatal("no container ran")
	}
	for name, s := range g.eng.Specs {
		if s.CPUs != 2.5 || s.MemoryMB != 6144 {
			t.Errorf("container %s ran with %v CPUs and %d MB", name, s.CPUs, s.MemoryMB)
		}
	}
}

// A V2 workflow that names no resources, or only some, gets the scheduler's defaults for the rest.
func TestV2ResourcesDefault(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	project := workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}
	run := g.start(g.workflow("Default size", v2Sized(project, nil)), "Default")
	if got := g.booked(run); got != "1|4294967296|21474836480" {
		t.Fatalf("defaults booked %s", got)
	}
	partial := g.start(g.workflow("More memory", v2Sized(project, &workflow.ContainerResources{MemoryMB: 8192})), "Partial")
	if got := g.booked(partial); got != "1|8589934592|21474836480" {
		t.Fatalf("partial booked %s", got)
	}
	g.pass()
	g.createSizes(run, 1, 1, 4096)
	g.createSizes(partial, 1, 1, 8192)
}

// A run placed again after its host was lost keeps the size it asked for.
func TestV2ResourcesSurviveHostLoss(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	srv := httptest.NewServer(anon(g.h))
	t.Cleanup(srv.Close)
	hostB := newV2Host(t, g, "host-b", srv.URL, nil)
	loseHost(t, g, "host-b", 10*time.Minute)
	g.pass()
	def := v2Sized(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}, &workflow.ContainerResources{CPUs: 3, MemoryMB: 5120, DiskGB: 25})
	def.Host = workflow.HostAuto
	run := g.start(g.workflow("Heavy", def), "Survive")
	g.pass()
	g.deliver()
	if status, host, _ := g.run(run); status != workflow.Running || host != "host-a" {
		t.Fatalf("run is %s on %q", status, host)
	}
	reconnectHost(t, g, "host-b")
	loseHost(t, g, "host-a", 6*time.Minute)
	g.pass()
	deliverHost(t, g, "host-b", hostB.w)
	if status, host, _ := g.run(run); status != workflow.Running || host != "host-b" {
		t.Fatalf("after the loss the run is %s on %q", status, host)
	}
	if got := g.booked(run); got != "3|5368709120|26843545600" {
		t.Fatalf("booked %s", got)
	}
	g.createSizes(run, 2, 3, 5120)
}

// A container start that is retried asks for the same size, even without the run's placement row.
func TestV2ResourcesSurviveAStartRetry(t *testing.T) {
	t.Parallel()
	for name, dropPlacement := range map[string]bool{"placed": false, "no placement row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			g.w.RunContainers = &scriptedRunContainers{RunContainers: g.m, localRepo: g.repo, failErrors: []error{
				errors.New("the run container failed: git clone: exit status 128: remote: Invalid username or token. Password authentication is not supported for Git operations."),
			}}
			def := v2GitHubDefinition()
			def.Resources = &workflow.ContainerResources{CPUs: 2, MemoryMB: 3072}
			run := g.start(g.workflow("Heavy", def), "Retry")
			g.pass()
			if dropPlacement {
				if _, err := g.d.Owner.Exec(t.Context(), `DELETE FROM run_placements WHERE run_id = $1`, run); err != nil {
					t.Fatal(err)
				}
			}
			g.deliver()
			g.createSizes(run, 2, 2, 3072)
		})
	}
}

// A size no host of the pool could ever give is refused when the run starts (409), and no run is
// left behind: started now, or waiting on another run first.
func TestV2ResourcesTooBigForThePool(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	project := workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}
	up := g.start(g.workflow("Upstream", v2Definition(project)), "Upstream")
	for what, r := range map[string]*workflow.ContainerResources{
		"CPUs":   {CPUs: 64},
		"memory": {MemoryMB: 262144},
		"disk":   {DiskGB: 8192},
	} {
		wf := g.workflow("Too much "+what, v2Sized(project, r))
		for _, extra := range []map[string]any{nil, {"dependsOn": []string{up}}} {
			code, _, body := g.tryStartV2(wf, "Too big", extra)
			if code != http.StatusConflict || !strings.Contains(body, "no host in the pool can take this run") || !strings.Contains(body, what+" to give in all") {
				t.Errorf("%s (%v): %d %s", what, extra, code, body)
			}
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE workflow_id = $1`, wf); n != 0 {
			t.Errorf("%s: %d runs left behind", what, n)
		}
	}
}

// A run held for its dependencies is released with the size it asked for.
func TestV2ResourcesSurviveDependencies(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	project := workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}
	up := g.start(g.workflow("Upstream", v2Definition(project)), "Upstream")
	g.launch(up)
	down := g.startV2(g.workflow("Heavy", v2Sized(project, &workflow.ContainerResources{CPUs: 2, MemoryMB: 6144})), "Downstream",
		map[string]any{"dependsOn": []string{up}})
	g.end(up, "")
	g.reconcileDeps()
	g.launch(down)
	g.createSizes(down, 1, 2, 6144)
}

func TestResourcesAreRefusedOnAV1Workflow(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	def := workflow.Starting
	def.Host = "host-1"
	def.Resources = &workflow.ContainerResources{CPUs: 2}
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "V1", def), sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "only a V2 workflow sets resources") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestResourcesChangeAppearsInProposalReview(t *testing.T) {
	t.Parallel()
	state := func(runtime string, r *workflow.ContainerResources) *workflow.WorkflowState {
		return &workflow.WorkflowState{Definition: workflow.Definition{Runtime: runtime, Resources: r}}
	}
	find := func(a, b *workflow.WorkflowState) *proposalChange {
		for _, c := range proposalChanges(a, b) {
			if c.Label == "Container resources" {
				return &c
			}
		}
		return nil
	}
	defaults := "1 CPU (default), 4096 MB memory (default), 20 GB disk (default)"
	big := &workflow.ContainerResources{CPUs: 4, MemoryMB: 16384}
	bigText := "4 CPUs, 16384 MB memory, 20 GB disk (default)"
	if c := find(state("v2", nil), state("v2", big)); c == nil || c.Before != defaults || c.After != bigText {
		t.Errorf("set: %+v", c)
	}
	if c := find(state("v2", big), state("v2", nil)); c == nil || c.Before != bigText || c.After != defaults {
		t.Errorf("cleared: %+v", c)
	}
	if c := find(nil, state("v2", big)); c == nil || c.Before != "" || c.After != bigText {
		t.Errorf("created: %+v", c)
	}
	if c := find(state("v2", big), state("v2", big)); c != nil {
		t.Errorf("unchanged: %+v", c)
	}
	if c := find(state("", nil), state("", nil)); c != nil {
		t.Errorf("V1: %+v", c)
	}
}

// An agent proposes resources through MCP: the inline panel names the change and offers the
// decision, and approving it saves them.
func TestResourcesProposalInlineReview(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	_, token := mintMCP(t, h)
	def := workflow.Starting
	def.Runtime, def.Host = workflow.RuntimeV2, ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "https://github.com/acme/app"}
	wf := createWorkflow(t, h, def)
	def.Resources = &workflow.ContainerResources{CPUs: 4, MemoryMB: 16384, DiskGB: 60}

	propose := func(args map[string]any) (id, embed, page string) {
		t.Helper()
		var res struct {
			ID       string `json:"id"`
			EmbedURL string `json:"embedURL"`
		}
		if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", args)), &res); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(res.EmbedURL)
		if err != nil {
			t.Fatal(err)
		}
		rec := call(t, anon(h), http.MethodGet, u.RequestURI(), "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("panel: %d %s", rec.Code, rec.Body)
		}
		return res.ID, extractEmbedToken(t, res.EmbedURL), rec.Body.String()
	}
	_, _, page := propose(map[string]any{"operation": "create", "summary": "Add a heavy build",
		"workflow": map[string]any{"name": "Heavy build", "description": "", "definition": def}})
	if !strings.Contains(page, "Container: 4 CPUs, 16384 MB memory, 60 GB disk") {
		t.Errorf("the create panel does not show its resources: %s", page)
	}
	id, embedToken, page := propose(map[string]any{"operation": "update", "summary": "Give it a bigger container", "workflowId": wf, "baseVersion": 1,
		"workflow": map[string]any{"name": "Reports app task", "description": "", "definition": def}})
	if !strings.Contains(page, "Container resources") {
		t.Errorf("the update panel does not name the change: %s", page)
	}
	if review := get(t, h, "/workflow-proposals/"+id, nil).Body.String(); !strings.Contains(review, "Container resources") || !strings.Contains(review, "16384 MB memory") {
		t.Errorf("the review page does not show the change")
	}
	rec := call(t, anon(h), http.MethodPost, "/embed/form/workflow-proposals/"+id+"/approve", "revision=1&token="+url.QueryEscape(embedToken),
		map[string]string{"Origin": "null", "Content-Type": "application/x-www-form-urlencoded", "Sec-Fetch-Site": "cross-site",
			"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	var saved string
	if err := d.Owner.QueryRow(t.Context(), `SELECT v.definition->'resources' FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1`, wf).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	var got workflow.ContainerResources
	if err := json.Unmarshal([]byte(saved), &got); err != nil || got != *def.Resources {
		t.Fatalf("saved resources %s (%v)", saved, err)
	}
}
