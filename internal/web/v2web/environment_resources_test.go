package v2web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Stop before delivering the create command. The host has a credential, but has yet to clone.
func resourceRun(t *testing.T) (*v2Rig, string, func(string, string, int) map[string]any) {
	t.Helper()
	g := newV2Rig(t)
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Resources = &workflow.ContainerResources{CPUs: 2, MemoryMB: 5120, DiskGB: 30}
	run := g.start(g.workflow("Setup", d), "Check the setup")
	g.pass()
	headers := map[string]string{"Authorization": "Bearer " + g.key}
	post := func(path, source string, want int) map[string]any {
		t.Helper()
		body := map[string]any{"container_id": "c", "generation": 0}
		if path == "credentials" {
			body["image_digest"] = testImageDigest
		} else if source != "" {
			body["source"], body["commit"] = source, strings.Repeat("a", 40)
			if path == "environment" {
				body["found"] = true
			}
		} else {
			delete(body, "generation")
		}
		if path == "environment/setup-builds" {
			delete(body, "generation")
		}
		b, _ := json.Marshal(body)
		rec := call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/"+path, string(b), headers)
		var out map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: HTTP %d, want %d", path, rec.Code, want)
		}
		return out
	}
	headers[runTokenHeader] = post("credentials", "", http.StatusCreated)["token"].(string)
	return g, run, post
}

func TestQueuedSizeFailureAlertsTheRunOwner(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Check size", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run := g.start(wf, "Check the setup")
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET answer_expected = true WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	// The queued request now exceeds the host's capacity, even when idle.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE run_placements SET req_mem = 40::bigint << 30 WHERE run_id = $1`, run); err != nil {
		t.Fatal(err)
	}
	next := g.start(wf, "Check a smaller setup")
	if err := g.h.App.Scheduler().Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status, host, _ := g.run(run); status != workflow.Failed || host != "" {
		t.Fatalf("impossible run: %s on %q", status, host)
	}
	if n := g.count(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'host_lost'`, run); n != 0 {
		t.Error("recorded a lost host before placement")
	}
	if n := g.count(`SELECT count(*) FROM workflow_run_events e JOIN workflow_runs r ON r.id = e.run_id
		WHERE e.run_id = $1 AND e.kind = 'error' AND e.text = r.error`, run); n != 1 {
		t.Error("missing size failure event")
	}
	if n := g.count(`SELECT count(*) FROM notices a JOIN workflow_runs r ON r.id = a.run_id
		WHERE a.kind = 'run.failed' AND a.run_id = $1 AND a.data->>'error' = r.error`, run); n != 1 {
		t.Error("missing failure alert for the answer-expected run")
	}
	if n := g.count(`SELECT count(*) FROM scheduler_decisions WHERE run_id = $1 AND outcome = 'failed'`, run); n != 1 {
		t.Error("missing scheduler refusal")
	}
	if _, host, _ := g.run(next); host != "host-a" {
		t.Fatal("the refusal blocked a smaller run")
	}
}

func TestEnvironmentPinDistinguishesPriorWork(t *testing.T) {
	t.Parallel()
	g, run, post := resourceRun(t)
	post("environment", "version: 1\nsetup: [make]\n", 200)
	for _, phase := range []string{"cloning", "failed", "creating", "setup"} {
		if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO run_container_events (run_id, account_id, at, host, container_id, generation, phase)
			SELECT run_id, account_id, pinned_at, 'host-a', 'c', 0, $2 FROM run_environments WHERE run_id = $1`, run, phase); err != nil {
			t.Fatal(err)
		}
		if got := post("environment/pinned", "", 200)["worked"]; (got == true) != (phase == "setup") {
			t.Fatalf("worked after %s = %v", phase, got)
		}
	}
}

func TestEnvironmentPinRecognizesWorkspaceWithoutPhaseReports(t *testing.T) {
	t.Parallel()
	g, run, post := resourceRun(t)
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET project_agent_id = 'finder' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	post("environment", "version: 1\nsetup: [make]\n", 200)
	if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO run_container_events (run_id, account_id, at, host, container_id, generation, phase)
		SELECT run_id, account_id, pinned_at - interval '1 minute', 'host-b', 'finder', 0, 'ready' FROM run_environments WHERE run_id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if post("environment/pinned", "", 200)["worked"] == true {
		t.Error("project finder counted as prior work")
	}
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET workspace_id = 'workspace', orchestrator_id = 'agent', step = 0 WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if post("environment/pinned", "", 200)["worked"] != true {
		t.Error("missed prior orchestrator without phase reports")
	}
}

func TestEnvironmentPinChargesOnlyTheIncreaseOnce(t *testing.T) {
	t.Parallel()
	g, run, post := resourceRun(t)
	// Just enough disk for the whole request, never enough for both sizes.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET disk_free = 64::bigint << 30 WHERE name = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	file := environmentYAML("1024", "resources: {cpus: 4, memoryMB: 4096, diskGB: 44}\n")
	first := post("environment", file, 200)
	placement := func() string {
		t.Helper()
		var v string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT concat_ws('/', xmin, req_cpus, req_mem >> 20, req_disk >> 30, services_mem >> 20)
			FROM run_placements WHERE run_id = $1`, run).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := placement()
	if !strings.HasSuffix(before, "/4/5120/44/1024") {
		t.Fatal(before)
	}
	// xmin also catches a second write of identical numbers.
	again := post("environment", "version: 1\nresources: {cpus: 16}\n", 200)
	replay := post("environment/pinned", "", 200)
	for _, got := range []map[string]any{first, again, replay} {
		if got["no_room"] != nil || got["source"] != file || got["cpus"] != 4.0 || got["memory_mb"] != 5120.0 {
			t.Fatalf("pin %v", got)
		}
	}
	if after := placement(); after != before {
		t.Fatalf("rebooked %s as %s", before, after)
	}
}

func TestPinRefusalSurvivesRepeatAndRead(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"cpus: 16", "memoryMB: 32768", "diskGB: 100"} {
		t.Run(resource, func(t *testing.T) {
			t.Parallel()
			g, _, post := resourceRun(t)
			if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET disk_free = 60::bigint << 30 WHERE name = 'host-a'`); err != nil {
				t.Fatal(err)
			}
			file := "version: 1\nresources: {" + resource + "}\n"
			why, _ := post("environment", file, 200)["no_room"].(string)
			if why == "" || post("environment", file, 200)["no_room"] != why || post("environment/pinned", "", 200)["no_room"] != why {
				t.Fatalf("lost refusal for %s: %q", resource, why)
			}
		})
	}
}

func TestResourcesAloneRequeueAndSizeTheNextContainer(t *testing.T) {
	t.Parallel()
	g, _ := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: "version: 1\nresources: {cpus: 3, memoryMB: 8192, diskGB: 80}\n"})
	free := func(n int) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET disk_free = $1::bigint << 30 WHERE name = 'host-a'`, n); err != nil {
			t.Fatal(err)
		}
	}
	free(50)
	run := g.startFixed(t)
	if status, _, _ := g.run(run); status != workflow.Queued {
		t.Fatalf("first start: %s", status)
	}
	if first := g.createArgs(run); first.CPUs != 1 || first.MemoryMB != 4096 {
		t.Fatal("the first container guessed the file's size")
	}
	free(120)
	g.pass()
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running || g.containerCreates(run) != 2 {
		t.Fatalf("second start: %s", status)
	}
	if next := g.createArgs(run); next.CPUs != 3 || next.MemoryMB != 8192 {
		t.Fatal("the next container lost the booking")
	}
	if n := g.count(`SELECT count(*) FROM run_placements WHERE run_id = $1 AND req_cpus = 3 AND req_mem = 8589934592 AND req_disk = 85899345920`, run); n != 1 {
		t.Fatal("lost the file's size")
	}
}

func TestEnvironmentCeilingOnAllSetupRoutes(t *testing.T) {
	t.Parallel()
	_, _, post := resourceRun(t)
	for _, path := range []string{"environment", "environment/tries", "environment/setup-builds"} {
		post(path, "version: 1\nresources: {memoryMB: 32769}\n", 400)
	}
	file := "version: 1\nresources: {cpus: 5, memoryMB: 10240}\n"
	if got := post("environment", file, 200); got["cpus"] != 5.0 || got["memory_mb"] != 10240.0 || got["no_room"] != nil {
		t.Fatalf("run: %v", got)
	}
}

func TestSeparateSetupsStartAtTheWorkflowSize(t *testing.T) {
	t.Parallel()
	g, run, post := resourceRun(t)
	// Leave room for both asks even if they incorrectly inherit the full placement.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET mem_total = 64::bigint << 30 WHERE name = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	// Simulate an already enlarged placement independently of the pin response.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE run_placements SET req_cpus = 5, req_mem = 10240::bigint << 20 WHERE run_id = $1`, run); err != nil {
		t.Fatal(err)
	}
	tried := post("environment/tries", environmentYAML("512", "resources: {cpus: 1, memoryMB: 6144}\n"), 200)
	saved := post("environment/setup-builds", environmentYAML("512", "resources: {cpus: 8, memoryMB: 1024}\n"), 200)
	if tried["cpus"] != 2.0 || tried["memory_mb"] != 6144.0 || saved["cpus"] != 8.0 || saved["memory_mb"] != 5120.0 {
		t.Errorf("want try 2/6144, saved 8/5120, got try %v/%v, saved %v/%v", tried["cpus"], tried["memory_mb"], saved["cpus"], saved["memory_mb"])
	}
	if g.count(`SELECT count(*) FROM containers WHERE kind = 'try' AND run_id = $1 AND mem >> 20 = 6656`, run) != 1 ||
		g.count(`SELECT count(*) FROM containers WHERE kind = 'build' AND run_id = $1 AND mem >> 20 = 5632`, run) != 1 {
		t.Fatal("wrong memory booking")
	}
}
