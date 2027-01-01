package v2rig

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (g *Rig) Count(q string, args ...any) int {
	g.T.Helper()
	var n int
	if err := g.D.Owner.QueryRow(g.T.Context(), q, args...).Scan(&n); err != nil {
		g.T.Fatal(err)
	}
	return n
}

func (g *Rig) QuotaGroup(used map[string]int, active string) string {
	g.T.Helper()
	exec := func(q string, args ...any) {
		g.T.Helper()
		if _, err := g.D.Owner.Exec(g.T.Context(), q, args...); err != nil {
			g.T.Fatal(err)
		}
	}
	exec(`UPDATE hosts SET providers = '[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5","label":"Claude Opus 5.5","thinking":["high"]}]}]'
		WHERE name = 'host-a'`)
	var members []any
	slot := 0
	for login, pct := range used {
		slot++
		exec(`INSERT INTO usage_accounts(provider,account,slot,first_seen,last_seen) VALUES('claude',$1,$2,now(),now())`, login, slot)
		exec(`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-a','claude',$1,true,now())`, login)
		exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
			VALUES('claude',$1,'7d',604800,$2,now()+interval '1 day',now(),now())`, login, pct)
		members = append(members, map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": "high",
			"login": login, "longWindow": "7d", "enabled": true})
	}
	exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-a','claude',$1,now(),now())`, active)
	body, _ := json.Marshal(map[string]any{"name": "Opus", "members": members})
	rec := webtest.Call(g.T, g.handler, http.MethodPost, "/api/model-groups", string(body), webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		g.T.Fatalf("model group: %d %s", rec.Code, rec.Body)
	}
	var mg workflow.ModelGroup
	if err := json.Unmarshal(rec.Body.Bytes(), &mg); err != nil {
		g.T.Fatal(err)
	}
	return mg.Token
}

func (g *Rig) OrchestratorPrompt(run string) string {
	g.T.Helper()
	var raw json.RawMessage
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT args FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&raw); err != nil {
		g.T.Fatal(err)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(raw, &ws); err != nil || ws.Agent == nil {
		g.T.Fatalf("create_workspace %s: %v", raw, err)
	}
	return ws.Agent.Prompt
}

func (g *Rig) StartedRun(wf, input string) (string, string) {
	g.T.Helper()
	run := g.Start(wf, input)
	webtest.Exec(g.T, g.D, `UPDATE hosts SET last_seen = now() WHERE name = 'host-a'`)
	g.Pass()
	if kinds := g.Deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		g.T.Fatalf("starting %s host-a ran %v", input, kinds)
	}
	if status, _, step := g.Run(run); status != workflow.Running || step != 0 {
		g.T.Fatalf("started run is %s at step %d", status, step)
	}
	return run, filepath.Join(g.State, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
}

func (g *Rig) Commit(work, name, body string) {
	g.T.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755); err != nil {
		g.T.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
		g.T.Fatal(err)
	}
	E2EGit(g.T, work, "add", name)
	E2EGit(g.T, work, "commit", "-q", "-m", "change "+name)
}

func (g *Rig) MoveCode(run, body string) (int, string) {
	g.T.Helper()
	rec := webtest.Call(g.T, webtest.Anon(g.handler), http.MethodPost, "/api/workflow-runs/"+run+"/moves", body, map[string]string{"Authorization": "Bearer " + g.Key})
	return rec.Code, rec.Body.String()
}

func (g *Rig) WorkMove(run, body string) string {
	g.T.Helper()
	rec := webtest.Call(g.T, webtest.Anon(g.handler), http.MethodPost, "/api/workflow-runs/"+run+"/moves", body, map[string]string{
		"Authorization":     "Bearer " + g.Key,
		runner.AgentsHeader: runner.EncodeRunAgents([]runner.RunAgent{{ID: "agent-1"}}),
	})
	if rec.Code != http.StatusOK {
		g.T.Fatalf("move %s: %d %s", body, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (g *Rig) LastMessage(run string) string {
	g.T.Helper()
	var text string
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&text); err != nil {
		g.T.Fatal(err)
	}
	return text
}

func (g *Rig) Review(run string) (decision string, reasons []string, files int) {
	g.T.Helper()
	var raw []byte
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT decision, reasons, coalesce(jsonb_array_length(files), -1) FROM signoff_reviews
		WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run).Scan(&decision, &raw, &files); err != nil {
		g.T.Fatal(err)
	}
	_ = json.Unmarshal(raw, &reasons)
	return decision, reasons, files
}

func (g *Rig) RemoteGit(args ...string) string {
	g.T.Helper()
	return strings.TrimSpace(E2EGit(g.T, strings.TrimPrefix(g.Repo, "file://"), args...))
}

func (g *Rig) DeliverUntil(what string, done func() bool) {
	g.T.Helper()
	for range 20 {
		if done() {
			return
		}
		g.Deliver()
	}
	if !done() {
		g.T.Fatalf("never: %s", what)
	}
}

func (g *Rig) LandStatuses() map[string]int {
	g.T.Helper()
	rows, err := g.D.Owner.Query(g.T.Context(), `SELECT status, count(*) FROM repo_land_requests GROUP BY status`)
	if err != nil {
		g.T.Fatal(err)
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

func (g *Rig) SockPost(run, route, body string) (int, string) {
	g.T.Helper()
	sock := filepath.Join(g.State, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	defer c.CloseIdleConnections()
	req, err := http.NewRequestWithContext(g.T.Context(), http.MethodPost, "http://agent/api/workflow-runs/"+run+route, strings.NewReader(body))
	if err != nil {
		g.T.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		g.T.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

func (g *Rig) SeenLive(run string) {
	g.T.Helper()
	if code, msg := g.SockPost(run, "/live-checks", `{"done":"It works."}`); code != http.StatusOK {
		g.T.Fatalf("live check: %d %s", code, msg)
	}
}

func (g *Rig) KeepsItsWork(run string) {
	g.T.Helper()
	if code, msg := g.SockMove(run, "", `{"move":"landed","nothing":"The work stays in the run."}`); code != http.StatusOK {
		g.T.Fatalf("nothing to land: %d %s", code, msg)
	}
}

func RowText(r []any) string {
	cells := make([]string, len(r))
	for i, c := range r {
		cells[i] = fmt.Sprint(c)
	}
	return strings.Join(cells, " ")
}

func (g *Rig) Collected(run string) (string, []string) {
	g.T.Helper()
	rows, err := g.D.Owner.Query(g.T.Context(), `SELECT head, kind FROM run_artifacts
		WHERE run_id = $1 AND reason = 'collect' AND uploaded_at IS NOT NULL`, run)
	if err != nil {
		g.T.Fatal(err)
	}
	defer rows.Close()
	head, kinds := "", []string{}
	for rows.Next() {
		var h, k string
		if err := rows.Scan(&h, &k); err != nil {
			g.T.Fatal(err)
		}
		head, kinds = h, append(kinds, k)
	}
	sort.Strings(kinds)
	return head, kinds
}

func (g *Rig) LiveCredentials(run string) (roots, gateway int) {
	g.T.Helper()
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT
		(SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL),
		(SELECT count(*) FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id WHERE c.run_id = $1 AND d.kind = 'gateway' AND d.revoked_at IS NULL)`,
		run).Scan(&roots, &gateway); err != nil {
		g.T.Fatal(err)
	}
	return roots, gateway
}

func (g *Rig) Accepted(run, agent, body string) string {
	g.T.Helper()
	code, msg := g.SockMove(run, agent, body)
	if code != http.StatusOK {
		g.T.Fatalf("%s: %d %s", body, code, msg)
	}
	return msg
}

func (g *Rig) CreateArgs(run string) hostclient.RunContainerCreateArgs {
	g.T.Helper()
	var raw json.RawMessage
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT args FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&raw); err != nil {
		g.T.Fatal(err)
	}
	var a hostclient.RunContainerCreateArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		g.T.Fatal(err)
	}
	return a
}

func (g *Rig) Page(run string) string {
	g.T.Helper()
	return webtest.Call(g.T, g.handler, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
}

func (g *Rig) Launch(run string) {
	g.T.Helper()
	g.Pass()
	g.Deliver()
	if status, host, _ := g.Run(run); status != workflow.Running || host != "host-a" {
		g.T.Fatalf("launched run %s is %s on %q", run, status, host)
	}
}

func (g *Rig) Orchestrator(run string) string {
	g.T.Helper()
	var orch string
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil {
		g.T.Fatal(err)
	}
	return orch
}

func (g *Rig) End(run, why string) {
	g.T.Helper()
	orch := g.Orchestrator(run)
	moves := []string{`{"move":"next","summary":"built"}`, `{"move":"done","summary":"checked"}`}
	if why != "" {
		moves = []string{`{"move":"fail","why":"` + why + `"}`}
	}
	for _, m := range moves {
		if code, msg := g.SockMove(run, orch, m); code != http.StatusOK {
			g.T.Fatalf("%s: %d %s", m, code, msg)
		}
		g.Deliver()
	}
}

func (g *Rig) Container(run string) string {
	g.T.Helper()
	var name string
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT container_id FROM containers WHERE run_id = $1 AND current`, run).Scan(&name); err != nil {
		g.T.Fatal(err)
	}
	return name
}

func (g *Rig) LastMessageTo(agent, like string) string {
	g.T.Helper()
	var text string
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1
		AND args->>'text' LIKE $2 ORDER BY created_at DESC, id DESC LIMIT 1`, agent, like).Scan(&text); err != nil {
		g.T.Fatalf("no message like %q to %s: %v", like, agent, err)
	}
	return text
}

func (g *Rig) V2RunRepo(run string) (repo, repoURL string) {
	g.T.Helper()
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT repo, coalesce(repo_url, '') FROM workflow_runs WHERE id = $1`, run).Scan(&repo, &repoURL); err != nil {
		g.T.Fatal(err)
	}
	return repo, repoURL
}

func (g *Rig) V2HostlessWorkflow(name string, project workflow.Project) (string, int64) {
	g.T.Helper()
	d := Definition(project)
	d.Host, d.Runtime = "", workflow.RuntimeV2
	body, _ := json.Marshal(map[string]any{"name": name, "definition": d})
	rec := webtest.Call(g.T, g.handler, http.MethodPost, "/api/workflows", string(body), webtest.SameOriginFetch)
	var created struct {
		ID string `json:"id"`
	}
	if _ = json.Unmarshal(rec.Body.Bytes(), &created); rec.Code != http.StatusCreated || created.ID == "" {
		g.T.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var acct int64
	if err := g.D.Owner.QueryRow(g.T.Context(), `SELECT account_id FROM workflows WHERE id = $1`, created.ID).Scan(&acct); err != nil {
		g.T.Fatal(err)
	}
	return created.ID, acct
}

func (g *Rig) StartV2(wf, input string, extra map[string]any) string {
	g.T.Helper()
	code, id, body := g.TryStartV2(wf, input, extra)
	if code != http.StatusCreated {
		g.T.Fatalf("start run: %d %s", code, body)
	}
	return id
}

func (g *Rig) TryStartV2(wf, input string, extra map[string]any) (int, string, string) {
	g.T.Helper()
	req := map[string]any{"workflowId": wf, "input": input}
	for k, v := range extra {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	rec := webtest.Call(g.T, g.handler, http.MethodPost, "/api/workflow-runs", string(b), webtest.SameOriginFetch)
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.ID, rec.Body.String()
}

func (g *Rig) ReconcileDeps() {
	g.T.Helper()
	if err := g.wf.ReconcileDependencies(g.T.Context()); err != nil {
		g.T.Fatal(err)
	}
}

func (g *Rig) RestartedHost() *hostclient.Watcher {
	g.T.Helper()
	m, err := runner.NewManager(g.Cfg)
	if err != nil {
		g.T.Fatal(err)
	}
	g.T.Cleanup(m.Close)
	return &hostclient.Watcher{RunContainers: m}
}

func (g *Rig) LandRequests(run string) int {
	g.T.Helper()
	return g.Count(`SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, run)
}

func (g *Rig) Refused(run, agent, body string, step int, want ...string) string {
	g.T.Helper()
	code, msg := g.SockMove(run, agent, body)
	if code != http.StatusConflict {
		g.T.Fatalf("%s: %d %s, want a refusal", body, code, msg)
	}
	for _, w := range want {
		if !strings.Contains(msg, w) {
			g.T.Fatalf("%s: the refusal lacks %q:\n%s", body, w, msg)
		}
	}
	if status, _, at := g.Run(run); status != workflow.Running || at != step {
		g.T.Fatalf("after the refused %s the run is %s at step %d, want running at step %d", body, status, at, step)
	}
	return msg
}

func WriteFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func SignoffDefinition(repo, policy string, requireHuman bool) workflow.Definition {
	d := Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: repo})
	d.Signoff = policy
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach's sign-off", Instructions: "Ask Zach to sign off.", RequireHumanSignoff: requireHuman},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Land the change."},
	}
	return d
}

type DigestSpy struct {
	mu   sync.Mutex
	msgs []webpush.Message
}

func (s *DigestSpy) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return 1, 0, nil
}

func (s *DigestSpy) Digests() []webpush.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webpush.Message
	for _, m := range s.msgs {
		if m.Tag == "signoff-digest" {
			out = append(out, m)
		}
	}
	return out
}

func (s *DigestSpy) Messages() []webpush.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]webpush.Message(nil), s.msgs...)
}
