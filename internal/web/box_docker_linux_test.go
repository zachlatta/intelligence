package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

func TestPersonalBoxOnDocker(t *testing.T) {
	t.Parallel()
	image, fence := requireGateDocker(t)
	bin, _ := botDockerTools(t, fence)
	toolDone := make(chan struct{}, 1)
	g, ch := newPDWRigWith(t, func(cfg *runner.HostConfig) {
		cfg.Engine, cfg.Network, cfg.Binary = runner.Docker{}, fence, bin
		upstream, err := url.Parse(cfg.GatewayURL)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle("/", httputil.NewSingleHostReverseProxy(upstream))
		mux.HandleFunc("/openai/backend-api/codex/responses", boxToolTurn(t, toolDone))
		model := httptest.NewServer(mux)
		t.Cleanup(model.Close)
		cfg.GatewayURL = model.URL
	}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	acct := g.h.acct.ID
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw"}); err != nil {
		t.Fatal(err)
	}
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	_, digest, _ := strings.Cut(image, "@")
	ownerExec(t, g.d, "DELETE FROM images WHERE kind='runtime'")
	publishTestImage(t, g.d, digest)
	ownerExec(t, g.d, "UPDATE images SET ref=$1 WHERE kind='runtime'", image)
	host := openStream(t, g.h, "host-a")
	ownerExec(t, g.d, "UPDATE hosts SET box_ready_at=now(),online_since=now()-interval '1 hour',last_seen=now(),lifecycle='ready'")
	api := func(path string, in, out any) {
		t.Helper()
		body, _ := json.Marshal(in)
		r := call(t, g.h, http.MethodPost, "/api/boxes"+path, string(body), hostJSON(g.key))
		if r.Code/100 != 2 {
			t.Fatalf("%s returned %d", path, r.Code)
		}
		if out != nil {
			if err := json.Unmarshal(r.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	h := g.m.Boxes()
	defer h.Close()
	t.Run("workflow", func(t *testing.T) { workflowBoxOnDocker(t, ctx, g, image, h, api) })
	ownerExec(t, g.d, "UPDATE hosts SET box_ready_at=now(),last_seen=now(),capacity_at=now() WHERE name='host-a'")
	var b box.Status
	api("", boxwire.Action{Request: uuid.NewString()}, &b)
	if b.Phase != "starting" {
		t.Fatalf("phase %s: %s", b.Phase, b.Reason)
	}

	var jobs []boxwire.Assignment
	api("/sync", struct{}{}, &jobs)
	if len(jobs) != 1 {
		t.Fatal("no assignment")
	}
	a := jobs[0]
	removed := false
	defer func() {
		if removed {
			return
		}
		if _, err := h.Stop(t.Context(), a); err != nil {
			t.Error(err)
		}
	}()
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := h.WaitReady(ctx, a); err != nil {
		t.Fatal(err)
	}
	api("/report", boxwire.Report{ID: b.ID, Generation: 1, Phase: "running"}, nil)
	first, _ := runner.ContainerName(a.ID, 1)
	activity := filepath.Join(g.cfg.StateDir, "boxes", a.ID, "1", "io", "activity")
	waitActivity := func(want string) {
		t.Helper()
		for until := time.Now().Add(15 * time.Second); time.Now().Before(until); {
			if data, err := os.ReadFile(activity); err == nil && string(data) == want {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		info, _ := docker(ctx, "exec", first, "ps", "-eo", "pid,ppid,comm")
		t.Fatalf("guest never reported %s: %s", want, info)
	}
	waitActivity("idle")

	// Codex keeps its code mode helper after exec. Only the job started
	// by that turn should prevent the idle warning.
	agent := openIdleBoxAgent(t, ctx, filepath.Dir(activity), toolDone)
	if out, err := docker(ctx, "exec", first, "sh", "-ec", `pid=$(cat /work/job.pid); test "$(cat /proc/$pid/comm)" = sleep`); err != nil {
		t.Fatalf("agent job missing: %s %v", out, err)
	}
	waitActivity("busy")
	ownerExec(t, g.d, "UPDATE boxes SET last_activity_at=now()-interval '25 hours' WHERE phase='running'")
	h.Reconcile(ctx, a)
	if g.count("SELECT count(*) FROM boxes WHERE phase='running' AND last_activity_at>now()-interval '1 hour'") != 1 {
		t.Fatal("agent job did not keep box active")
	}
	if _, err := docker(ctx, "exec", first, "sh", "-ec", `kill "$(cat /work/job.pid)"`); err != nil {
		t.Fatal(err)
	}

	report, err := json.Marshal(map[string]string{agent.ID: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	waitActivity(string(report))
	if out, err := docker(ctx, "exec", first, "ps", "-eo", "args"); err != nil || !strings.Contains(out, "/codex-code-mode-host --listen grpc+stdio://") {
		t.Fatalf("missing code mode helper: %v", err)
	}
	ownerExec(t, g.d, "UPDATE boxes SET last_activity_at=now()-interval '23 hours 30 minutes' WHERE phase='running'")
	h.Reconcile(ctx, a)
	if g.count("SELECT count(*) FROM boxes WHERE phase='running' AND idle_warned_at IS NOT NULL") != 1 {
		t.Fatal("idle provider prevented idle warning")
	}

	if _, err := docker(ctx, "exec", "-d", first, "sleep", "8"); err != nil {
		t.Fatal(err)
	}
	waitActivity("busy")
	h.Reconcile(ctx, a)
	if g.count("SELECT count(*) FROM boxes WHERE phase='running' AND idle_warned_at IS NULL") != 1 {
		t.Fatal("work did not clear warning")
	}
	waitActivity(string(report))
	ownerExec(t, g.d, "UPDATE hosts SET last_seen=now() WHERE name='host-a'")
	var ticket boxwire.Ticket
	api("/"+b.ID+"/exec", boxwire.Action{Generation: 1, Args: []string{"bash", "-ec", `test "$PASEO_HOME" = /work/.paseo
 test ! -e /run/intelligence/sock/gateway.json
 for tool in claude codex agy paseo; do command -v "$tool" >/dev/null; done
 curl -fsS -H "Authorization: Bearer $PDW_CLIENT_NAME:$PDW_SECRET_TOKEN" -H 'Content-Type: application/json' -d '{"name":"start-here","format":"markdown"}' "$PDW_API_URL/api/tools/skills__skill_read" | grep -q 'Start here'
 echo saved > /work/file
 echo ready`}}, &ticket)
	ws, err := boxwire.Dial(ctx, g.cfg.Server, g.key, ticket.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	f, err := host.ReadFrame(ctx)
	for err == nil && f.Box == nil {
		f, err = host.ReadFrame(ctx)
	}
	if err != nil || f.Box == nil || f.Box.ID != b.ID {
		t.Fatalf("control %v", err)
	}
	go h.Display(ctx, *f.Box)
	var result string
	for {
		p, err := boxwire.Receive(ctx, ws, true)
		if err != nil {
			t.Fatal(err)
		}
		if p[1] == boxwire.Exit {
			if boxwire.Code(p) != 0 || !strings.Contains(result, "ready") {
				t.Fatalf("exec failed %d", boxwire.Code(p))
			}
			break
		}
		if p[1] == boxwire.Output {
			result += string(p[2:])
		}
	}
	api("/"+b.ID+"/stop", boxwire.Action{Generation: 1}, nil)
	hash, err := h.Stop(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	api("/report", boxwire.Report{ID: b.ID, Generation: 1, Phase: "stopped", Manifest: hash}, nil)
	if g.count("SELECT count(*) FROM run_credentials WHERE shell_id IS NOT NULL AND revoked_at IS NULL") != 0 {
		t.Error("credential survived stop")
	}
	api("/"+b.ID+"/resume", boxwire.Action{Generation: 1}, nil)
	api("/sync", struct{}{}, &jobs)
	if len(jobs) != 1 || jobs[0].Generation != 2 || jobs[0].Session == a.Session {
		t.Fatal("no fresh generation")
	}
	a = jobs[0]
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := h.WaitReady(ctx, a); err != nil {
		t.Fatal(err)
	}
	name, _ := runner.ContainerName(a.ID, 2)
	out, err := docker(ctx, "exec", name, "cat", "/work/file")
	if err != nil || strings.TrimSpace(out) != "saved" {
		t.Fatal("disk not preserved")
	}

	api("/report", boxwire.Report{ID: b.ID, Generation: 2, Phase: "running"}, nil)
	if _, err := docker(ctx, "exec", name, "sh", "-ec", "mkdir -p /work/go/pkg/mod/x; touch /work/go/pkg/mod/x/go.mod; chmod 444 /work/go/pkg/mod/x/go.mod; chmod 555 /work/go/pkg/mod/x"); err != nil {
		t.Fatal(err)
	}
	api("/"+b.ID+"/stop", boxwire.Action{Generation: 2}, nil)
	hash, err = h.Stop(ctx, a)
	if err != nil || hash == "" {
		t.Fatalf("stop: %v", err)
	}
	api("/report", boxwire.Report{ID: b.ID, Generation: 2, Phase: "stopped", Manifest: hash}, nil)
	path := "/" + b.ID + "/remove"
	if r := call(t, g.h, http.MethodPost, "/api/boxes"+path, `{"Generation":2}`, hostJSON(g.key)); r.Code != 409 {
		t.Fatal("unconfirmed discard")
	}
	api(path, boxwire.Action{Generation: 2, Manifest: hash}, nil)
	if g.count("SELECT count(*) FROM box_bookings WHERE host='host-a'") != 1 {
		t.Fatal("released booking before discard")
	}
	api("/sync", struct{}{}, &jobs)
	if len(jobs) != 1 || jobs[0].Phase != "removing" {
		t.Fatalf("no discard assignment")
	}
	h.Reconcile(ctx, jobs[0])
	if g.count("SELECT count(*) FROM box_bookings WHERE host='host-a'") != 0 {
		t.Fatal("discard retained booking")
	}
	removed = true
}

func boxToolTurn(t *testing.T, done chan<- struct{}) http.HandlerFunc {
	// Only the first response should launch a job, even if the daemon
	// asks the model for metadata after the turn.
	var once sync.Once
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Type string
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("model input: %v", err)
			http.Error(w, "bad request", 400)
			return
		}
		type object = map[string]any
		item := object{"type": "message", "role": "assistant", "id": "answer", "content": []object{{"type": "output_text", "text": "done"}}}
		once.Do(func() {
			item = object{"type": "custom_tool_call", "name": "exec", "call_id": "job", "id": "task", "input": `text(await tools.exec_command({cmd:"setsid -f sh -c 'echo $$ >/work/job.pid; exec sleep 120' </dev/null >/dev/null 2>&1"}))`}
		})
		for _, in := range req.Input {
			if in.Type == "custom_tool_call_output" {
				select {
				case done <- struct{}{}:
				default:
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		id := uuid.NewString()
		for _, event := range []object{
			{"type": "response.created", "response": object{"id": id}},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": object{"id": id, "usage": object{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
		} {
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
		}
	}
}

func openIdleBoxAgent(t *testing.T, ctx context.Context, ioDir string, done <-chan struct{}) paseo.Agent {
	t.Helper()
	dir, err := os.Open(ioDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	token, err := os.ReadFile(filepath.Join(dir.Name(), runner.PaseoCredName))
	if err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), runner.PaseoSockName)
	pc, err := paseo.Dial(ctx, paseo.Target{URL: runner.PaseoSockURL, Socket: socket, ClientID: "test-box", Token: strings.TrimSpace(string(token))})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	agent, err := pc.CreateAgent(ctx, paseo.CreateAgent{Cwd: "/work", Provider: "codex", Mode: paseo.UnattendedMode("codex"), Title: "Job", Prompt: "Start a background job"})
	if err != nil {
		t.Fatal(err)
	}
	timeout := time.After(45 * time.Second)
	for done != nil {
		select {
		case <-pc.Events():
		case <-pc.Done():
			t.Fatalf("Paseo disconnected before tool result: %v", pc.Err())
		case <-done:
			done = nil
		case <-timeout:
			t.Fatal("no tool result")
		}
	}
	for until := time.Now().Add(15 * time.Second); time.Now().Before(until); {
		agents, err := pc.Agents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range agents {
			if a.ID == agent.ID && a.Status == "idle" {
				return a
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("agent never became idle")
	return agent
}

func workflowBoxOnDocker(t *testing.T, ctx context.Context, g *v2Rig, image string, h *runner.BoxHost, api func(string, any, any)) {
	t.Helper()
	acct := g.h.acct.ID
	run := uuid.NewString()
	ownerExec(t, g.d, "INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES($1,'Box task',1,now(),now())", acct)
	ownerExec(t, g.d, "INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) SELECT id,1,$1,'{}',now() FROM workflows WHERE name='Box task'", acct)
	ownerExec(t, g.d, "INSERT INTO workflow_runs(id,account_id,workflow_id,version,host,title,input,status,runtime,created_at,updated_at) SELECT $1,$2,id,1,'host-a','Task','Test','starting','container',now(),now() FROM workflows WHERE name='Box task'", run, acct)
	ownerExec(t, g.d, "INSERT INTO run_placements(account_id,run_id,host,req_cpus,req_mem,req_disk,queued_at,placed_at) VALUES($1,$2,'host-a',2,4294967296,500,now(),now())", acct, run)
	s := box.Store{DB: g.d.Owner, Now: time.Now}
	owner := box.Workflow{Account: acct, RunID: run}
	spec := box.Spec{Request: uuid.NewString(), Image: image}
	b, err := s.Create(ctx, owner, spec)
	key := b.Key
	if err != nil {
		t.Fatal(err)
	}
	syncJob := func(phase string) boxwire.Assignment {
		t.Helper()
		var jobs []boxwire.Assignment
		api("/sync", struct{}{}, &jobs)
		if len(jobs) != 1 || jobs[0].ID != key.ID || jobs[0].Phase != phase || jobs[0].Session != "" || jobs[0].RunID != run {
			t.Fatalf("missing workflow assignment for %s: %+v", phase, jobs)
		}
		return jobs[0]
	}
	a := syncJob("starting")
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	removed := false
	defer func() {
		if !removed {
			_, _ = h.Stop(t.Context(), a)
		}
	}()
	if err := h.WaitReady(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.Reconcile(ctx, a)
	if g.count("SELECT count(*) FROM boxes WHERE id=$1 AND phase='running'", key.ID) != 1 {
		t.Fatal("workflow failed to reach running")
	}
	if g.count("SELECT count(*) FROM shell_sessions") != 0 || g.count("SELECT count(*) FROM secret_approvals WHERE shell_id IS NOT NULL") != 0 {
		t.Fatal("personal authority for workflow")
	}
	if g.count("SELECT count(*) FROM run_credentials WHERE run_id=$1 AND revoked_at IS NULL", run) != 1 {
		t.Fatal("expected live run credential")
	}
	for _, action := range []string{"attach", "exec", "stop", "resume", "remove"} {
		if r := call(t, g.h, http.MethodPost, "/api/boxes/"+key.ID+"/"+action, `{"Generation":1,"Args":["true"]}`, hostJSON(g.key)); r.Code/100 == 2 {
			t.Fatalf("personal %s allowed", action)
		}
	}
	a = syncJob("running")
	if _, err := s.Attach(ctx, owner, key, ""); err == nil {
		t.Fatal("workflow got an interactive terminal")
	}
	term, err := s.Exec(ctx, owner, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(ctx, a, term, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("empty command opened a shell")
	}
	var out strings.Builder
	code, err := h.Exec(ctx, a, term, []string{"sh", "-c", "printf shared; exit 7"}, &out, io.Discard)
	if err != nil || code != 7 || out.String() != "shared" {
		t.Fatalf("workflow exec %d %q %v", code, out.String(), err)
	}
	if err := s.Detach(ctx, owner, key, term, &code); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx, owner, key); err != nil {
		t.Fatal(err)
	}
	if g.count("SELECT count(*) FROM run_credentials WHERE run_id=$1 AND revoked_at IS NULL", run) != 0 {
		t.Fatal("workflow credential survived stop")
	}
	h.Reconcile(ctx, syncJob("stopping"))
	stopped, err := s.Status(ctx, owner, key.ID)
	if err != nil || stopped.Phase != "stopped" || stopped.Manifest == "" {
		t.Fatalf("stopped %+v %v", stopped, err)
	}
	if err := s.Delete(ctx, owner, key, stopped.Manifest); err != nil {
		t.Fatal(err)
	}
	h.Reconcile(ctx, syncJob("removing"))
	if b, err := s.Status(ctx, owner, key.ID); err != nil || b.Phase != "deleted" {
		t.Fatalf("deleted %+v %v", b, err)
	}
	removed = true
	if g.count("SELECT count(*) FROM shell_sessions") != 0 || g.count("SELECT count(*) FROM secret_approvals WHERE shell_id IS NOT NULL") != 0 {
		t.Fatal("workflow created personal access")
	}
}
