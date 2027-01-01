package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gateway"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// startHereBody is the start-here skill as the fake PDW's skills connection serves it.
const startHereBody = "# Start here\n\nRead all of it, uncut.\n\nEnd of start-here.\n"

// fakePDWUpstream is PDW as the secret broker's pdw engine and the gateway's /pdw/ route reach
// it: the delegated issuer, which mints and revokes child tokens, and the tools API, which takes
// only a live child, sent as the pdw CLI sends it (Bearer <client>:<token>).
type fakePDWUpstream struct {
	srv *httptest.Server

	mu       sync.Mutex
	n        int
	children map[string]string // bearer credential "<name>:<token>" → the child's name (intelligence-run-<run>-<generation>)
	proposed []string          // the principal of each propose_mutation, as PDW records requested_by_principal
	who      map[string]string // child's name → its principal
	// refuseBots is how PDW refuses to name a bot: 403, its issuer may not assert the principal, or
	// 400, it knows no child of a bot's shape. 0: it takes the name.
	refuseBots int
	calls      []string // "<tool> <child name>" for each tools call PDW answered ("list" for the tool list)
}

func newFakePDWUpstream(t *testing.T) *fakePDWUpstream {
	t.Helper()
	p := &fakePDWUpstream{children: map[string]string{}, who: map[string]string{}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakePDWUpstream) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/tokens/children":
		// The issuer, as the broker sends it: Bearer <its client name>:<the root it sealed>.
		if _, tok, _ := strings.Cut(r.Header.Get("Authorization"), ":"); tok != "example-issuer" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var in struct {
			Name      string            `json:"name"`
			Principal string            `json:"parent_principal"`
			Labels    map[string]string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if bot, ok := strings.CutPrefix(in.Principal, "bot:"); ok && (!strings.HasPrefix(in.Name, "intelligence-bot-") || in.Labels["bot_id"] != bot) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if p.refuseBots == http.StatusForbidden && strings.HasPrefix(in.Principal, "bot:") ||
			p.refuseBots == http.StatusBadRequest && strings.HasPrefix(in.Name, "intelligence-bot-") {
			w.WriteHeader(p.refuseBots)
			return
		}
		p.who[in.Name] = in.Principal
		p.n++
		id, tok := fmt.Sprintf("child-%d", p.n), fmt.Sprintf("pdw-child-secret-%d", p.n)
		p.children[in.Name+":"+tok] = in.Name
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "info": map[string]any{"id": id, "expires_at": time.Now().Add(8 * time.Hour)}})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/tokens/children/"):
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/api/tools" || strings.HasPrefix(r.URL.Path, "/api/tools/"):
		// PDW's tools API answers {"ok": true, "data": ...}; the pdw CLI prints data. A connection
		// tool's data is its MCP result, the skill as JSON text.
		child, ok := p.children[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"ok":false,"error":"unauthorized"}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/tools" {
			p.calls = append(p.calls, "list "+child)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": []map[string]string{{"name": "skills__skill_read"}, {"name": "intelligence__query"}}})
			return
		}
		tool := strings.TrimPrefix(r.URL.Path, "/api/tools/")
		p.calls = append(p.calls, tool+" "+child)
		if tool == "propose_mutation" {
			p.proposed = append(p.proposed, p.who[child])
		}
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if tool == "skills__skill_read" && in["name"] == "start-here" {
			text := startHereBody
			if in["format"] != "markdown" {
				skill, _ := json.Marshal(map[string]any{"name": "start-here", "body": startHereBody})
				text = string(skill)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}})
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (p *fakePDWUpstream) answered() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// hostIs is the gateway's tailnet lookup: every caller is host.
type hostIs string

func (h hostIs) WhoIs(context.Context, netip.Addr) (string, error) { return string(h), nil }

// pdwChain is the rest of PDW's path from a run container: the gateway's /pdw/ route (the real
// SecretRoutes with the real token verifier), the secret broker on its Unix socket (the real
// Broker with the pdw engine), and a fake PDW.
type pdwChain struct {
	pdw    *fakePDWUpstream
	broker *secretbroker.Broker
	admin  *secretbroker.Admin
	sock   string
	answer *atomic.Pointer[func(*secretbroker.Decision)]
}

// brokerRequests is the server's client of the chain's broker. answer, when set, is given each of
// the broker's decisions before the server is.
type brokerRequests struct {
	*secretbroker.Client
	answer *atomic.Pointer[func(*secretbroker.Decision)]
}

func (c brokerRequests) Evaluate(ctx context.Context, account int64, o secretbroker.Owner, reqs []secretbroker.Requested) ([]secretbroker.Decision, error) {
	ds, err := c.Client.Evaluate(ctx, account, o, reqs)
	if f := c.answer.Load(); f != nil {
		for i := range ds {
			(*f)(&ds[i])
		}
	}
	return ds, err
}

// newPDWRig is a V2 rig whose containers' gateway is a real gateway in front of a real secret
// broker, which the server asks at admission (SecretRequests, as BROKER_SOCKET sets it).
func newPDWRig(t *testing.T) (*v2Rig, *pdwChain) {
	t.Helper()
	return newPDWRigWith(t, nil, nil)
}

// newPDWRigWith is newPDWRig with the host's runner configured by host and, when github is set, the
// broker minting its containers' git credentials from that GitHub App.
func newPDWRigWith(t *testing.T, host func(*runner.HostConfig), github *secretbroker.GitHubApp) (*v2Rig, *pdwChain) {
	t.Helper()
	var routes atomic.Pointer[gateway.SecretRoutes]
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := routes.Load(); s != nil {
			s.ServeHTTP(w, r)
			return
		}
		http.Error(w, "gateway not ready", http.StatusServiceUnavailable)
	}))
	t.Cleanup(gw.Close)
	dir, err := os.MkdirTemp("", "pb") // a Unix socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "b.sock")
	answer := &atomic.Pointer[func(*secretbroker.Decision)]{}
	g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
		c.GatewayURL = gw.URL
		if host != nil {
			host(c)
		}
	}, func(c *Config) {
		c.SecretRequests = brokerRequests{secretbroker.NewClient(sock), answer}
		if github != nil {
			c.GitCredentials = secretbroker.NewClient(sock)
		}
	})

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	g.eng.Mu.Lock()
	g.eng.Gateway = true
	g.eng.Mu.Unlock()
	ch := &pdwChain{pdw: newFakePDWUpstream(t), admin: &secretbroker.Admin{DB: g.d.Owner}, sock: sock, answer: answer}
	ch.broker = &secretbroker.Broker{DB: dbtest.SecretBroker(t, g.d), Box: box, GitHub: github,
		PDW: secretbroker.NewPDWEngine(secretbroker.PDWConfig{URL: ch.pdw.srv.URL})}
	ln, err := secretbroker.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- secretbroker.Serve(ctx, ch.broker, ln, "test") }()
	t.Cleanup(func() { stop(); <-done })
	routes.Store(&gateway.SecretRoutes{Verifier: &gatewayauth.Verifier{DB: g.d.Owner}, WhoIs: hostIs("host-a"),
		Source: gateway.BrokerSecrets{Client: secretbroker.NewClient(sock)}, Logf: t.Logf})
	return g, ch
}

// container is the name of run's newest container.
func (g *v2Rig) container(run string) string {
	g.t.Helper()
	var name string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT container_id FROM containers WHERE run_id = $1 AND current`, run).Scan(&name); err != nil {
		g.t.Fatal(err)
	}
	return name
}

// agentEnv is the environment run's agents start with in its container.
func (g *v2Rig) agentEnv(run string) map[string]string {
	g.t.Helper()
	name := g.container(run)
	g.eng.Mu.Lock()
	defer g.eng.Mu.Unlock()
	env := map[string]string{}
	for _, kv := range g.eng.AgentEnv[name] {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// runHome is run's container's HOME (/work/home) on the host.
func (g *v2Rig) runHome(run string) string {
	g.t.Helper()
	name := g.container(run)
	g.eng.Mu.Lock()
	defer g.eng.Mu.Unlock()
	return filepath.Join(g.eng.HostEnv(g.eng.Specs[name])[runner.EnvWork], "home")
}

// pdwCall is one of run's agents calling a PDW tool with its pdw CLI: POST <PDW_API_URL>/api/tools/
// <tool> with the CLI's bearer, <PDW_CLIENT_NAME>:<PDW_SECRET_TOKEN>, from the agent's own
// environment, so through the runner's relay, the gateway and the broker. It answers the status,
// the body and the error type of a gateway refusal.
func (g *v2Rig) pdwCall(run, tool, body string) (int, string, string) {
	g.t.Helper()
	return g.pdwRequest(run, http.MethodPost, "/api/tools/"+tool, body)
}

// pdwList is `pdw list` from run's agents: GET <PDW_API_URL>/api/tools.
func (g *v2Rig) pdwList(run string) (int, string, string) {
	g.t.Helper()
	return g.pdwRequest(run, http.MethodGet, "/api/tools", "")
}

func (g *v2Rig) pdwRequest(run, method, path, body string) (int, string, string) {
	g.t.Helper()
	env := g.agentEnv(run)
	if env["PDW_API_URL"] == "" {
		g.t.Fatalf("run %s's agents have no PDW_API_URL", run) // never the environment itself
	}
	var rd io.Reader
	if body != "" {
		rd = bytes.NewBufferString(body)
	}
	req, err := http.NewRequestWithContext(g.t.Context(), method, env["PDW_API_URL"]+path, rd)
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env["PDW_CLIENT_NAME"]+":"+env["PDW_SECRET_TOKEN"])
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var refusal struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &refusal)
	return resp.StatusCode, string(b), refusal.Error.Type
}

// pdwCLI is the real pdw binary for pdwRun: INTELLIGENCE_TEST_PDW_CLI, else pdw on PATH, else ""
// (the image build's test stage has none, and checks the same path through pdwCall).
func pdwCLI() string {
	if p := os.Getenv("INTELLIGENCE_TEST_PDW_CLI"); p != "" {
		return p
	}
	p, _ := exec.LookPath("pdw")
	return p
}

// pdwRun runs the real pdw CLI as one of run's agents runs it: with the agent's environment (its
// PDW_ settings, from the runner, and no other), HOME the run's home and no config of its own, so it
// reaches PDW only through the run's relay. It answers the exit status and the combined output.
func (g *v2Rig) pdwRun(cli, run string, args ...string) (int, string) {
	g.t.Helper()
	home := g.runHome(run)
	var env []string
	for k, v := range g.agentEnv(run) {
		if k != "HOME" && k != "XDG_CONFIG_HOME" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "PDW_NO_AUTO_UPDATE=1")
	ctx, cancel := context.WithTimeout(g.t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, args...)
	cmd.Env, cmd.Dir = env, home
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		g.t.Fatalf("running pdw: %v", err)
	}
	return code, string(out)
}

// grantsOf is every secret_grants row of the account: kind, principal, approval and access.
func (g *v2Rig) grantsOf() []string {
	g.t.Helper()
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT principal_kind || ' ' || principal || ' ' || coalesce(approval, '-') || ' ' || coalesce(access, '-')
		|| ' ' || (revoked_at IS NULL)::text FROM secret_grants ORDER BY granted_at, id`)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			g.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		g.t.Fatal(err)
	}
	return out
}

const startHereCall = `{"name":"start-here","format":"markdown"}`

// A V2 workflow that never opted into PDW gets it as a V1 run's agents do, end to end, through
// the run's own route only: its container's agents are told at startup to read start-here with
// pdw, and that call goes from the agent's environment through the runner's relay, the gateway's
// /pdw/ route (the real token verifier) and the secret broker (requested ∩ granted, on its socket)
// to PDW with the run's own read-only child token, never a host credential. The owner's grants
// decide every run, and nothing grants anything by default: a run whose workflow is granted reads
// start-here and Intelligence's query, and is refused writes (read-only by default); a per-run
// approval answers intelligence_approval_pending until the owner approves it, then reads; a
// denied one is refused; a workflow with no grant, or an account with no PDW set up, is refused;
// and a workflow that opts out (pdw none) gets no route, no pdw and no startup reminder. Every
// grant is the owner's own, unchanged by the runs.
func TestV2DefaultPDWEndToEnd(t *testing.T) {
	t.Parallel()
	g, ch := newPDWRig(t)
	ctx := t.Context()
	project := workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}
	def := func() workflow.Definition { return v2Definition(project) } // names no pdw: an older definition's shape

	// Before PDW is set up for the account: the run asks for nothing and its calls are refused.
	early := g.workflow("Early", def())
	earlyRun := g.start(early, "Read the warehouse")
	g.pass()
	g.deliver()
	if code, body, typ := g.pdwCall(earlyRun, "skills__skill_read", startHereCall); code != http.StatusForbidden || typ != "intelligence_forbidden" ||
		!strings.Contains(body, "not in this account's secret catalog") {
		t.Fatalf("before PDW is set up: %d %s %s", code, typ, body)
	}

	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT account_id FROM workflows WHERE id = $1`, early).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	granted, pending, denied, missing := g.workflow("Granted", def()), g.workflow("Pending", def()), g.workflow("Denied", def()), g.workflow("Missing", def())
	opted := def()
	opted.PDW = workflow.PDWNone
	out := g.workflow("Opted out", opted)
	for wf, approval := range map[string]string{granted: "", pending: "per_run", denied: "per_run"} {
		if _, err := ch.admin.Grant(ctx, acct, "owner", secretbroker.GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: wf, Approval: approval}); err != nil {
			t.Fatal(err)
		}
	}
	before := g.grantsOf()

	runs := map[string]string{}
	for name, wf := range map[string]string{"granted": granted, "pending": pending, "denied": denied, "missing": missing, "out": out} {
		runs[name] = g.start(wf, "Read the warehouse")
	}
	g.pass()
	g.deliver()
	for name, run := range runs {
		if st, _, _ := g.run(run); st != workflow.Running {
			t.Fatalf("the %s run is %s, want running", name, st)
		}
	}

	// Every run that did not opt out is told at startup, in its agents' own instructions, to read
	// start-here with pdw, and its agents' pdw is set up for the run's route with no credential.
	// Each orchestrator is told the access its run has now: one waiting for the owner's approval has
	// none yet (the denied one is denied below, so it waits here too).
	awaiting := "no access yet: the owner has not approved PDW for this run"
	told := map[string]string{"granted": "read-only access", "pending": awaiting, "denied": awaiting, "missing": "no access now"}
	for _, name := range []string{"granted", "pending", "denied", "missing"} {
		run := runs[name]
		if p := g.orchestratorPrompt(run); !strings.Contains(p, "PDW in this V2 run: its agents have "+told[name]) {
			t.Fatalf("the %s run's orchestrator is not told it has %s", name, told[name])
		}
		b, err := os.ReadFile(filepath.Join(g.runHome(run), ".claude", "CLAUDE.md"))
		if err != nil || !strings.Contains(string(b), runner.PDWStartupCall) {
			t.Fatalf("the %s run's agents are not told to read start-here at startup (%v): %s", name, err, b)
		}
		env := g.agentEnv(run)
		if env["PDW_SECRET_TOKEN"] != runner.RelayPlaceholder || !strings.HasPrefix(env["PDW_API_URL"], "http://127.0.0.1:") {
			t.Fatalf("the %s run's pdw is not on its relay: PDW_API_URL %q", name, env["PDW_API_URL"])
		}
		if p := g.orchestratorPrompt(run); !strings.Contains(p, runner.PDWStartupCall) {
			t.Fatalf("the %s run's orchestrator is not told about PDW's startup read", name)
		}
	}

	// Granted: the tool list, start-here and Intelligence's query read through the run's own
	// child; a write is refused, since the default is read-only.
	if code, body, _ := g.pdwList(runs["granted"]); code != http.StatusOK || !strings.Contains(body, "skills__skill_read") {
		t.Fatalf("the granted run's tool list: %d %s", code, body)
	}
	code, body, _ := g.pdwCall(runs["granted"], "skills__skill_read", startHereCall)
	if code != http.StatusOK || !strings.Contains(body, "End of start-here.") {
		t.Fatalf("the granted run's start-here read: %d %s", code, body)
	}
	// Intelligence's reads in its guide's order: readme, schema_overview and describe_table, then
	// query. Its other tools (here a proposal and a model pick) are refused before they reach PDW.
	for _, c := range [][2]string{{"intelligence__readme", `{}`}, {"intelligence__schema_overview", `{}`},
		{"intelligence__describe_table", `{"table":"workflow_runs"}`}, {"intelligence__query", `{"query":"SELECT 1"}`}} {
		if code, body, _ := g.pdwCall(runs["granted"], c[0], c[1]); code != http.StatusOK {
			t.Fatalf("the granted run's %s: %d %s", c[0], code, body)
		}
	}
	for _, tool := range []string{"intelligence__propose_mutation", "intelligence__suggest_model", "intelligence__readme_x", "connection_call"} {
		if code, body, typ := g.pdwCall(runs["granted"], tool, `{}`); code != http.StatusForbidden || typ != "intelligence_forbidden" {
			t.Fatalf("the granted run's %s with read access: %d %s %s", tool, code, typ, body)
		}
	}
	if code, body, typ := g.pdwCall(runs["granted"], "propose_mutation", `{}`); code != http.StatusForbidden || typ != "intelligence_forbidden" || !strings.Contains(body, "read") {
		t.Fatalf("a write with default read access: %d %s %s", code, typ, body)
	}
	var access, workflowLabel string
	if err := g.d.Owner.QueryRow(ctx, `SELECT access FROM secret_requests WHERE run_id = $1`, runs["granted"]).Scan(&access); err != nil || access != "read" {
		t.Fatalf("the granted run requested %q (%v), want read", access, err)
	}
	if err := g.d.Owner.QueryRow(ctx, `SELECT coalesce(e.data->>'detail', '') FROM audit e
		JOIN derived_credentials d ON d.id::text = e.data->>'derived_credential_id' WHERE e.action = 'secret.mint' AND d.kind = 'pdw_token'`).Scan(&workflowLabel); err != nil ||
		!strings.Contains(workflowLabel, granted) {
		t.Fatalf("the child was not minted for the granted workflow: %q %v", workflowLabel, err)
	}

	// The startup read as the agents run it: the real pdw CLI, the command in their startup
	// reminder, whole and unpiped, through the run's relay. Where there is no pdw (the image
	// build's test stage), pdwCall above sends what it sends.
	cli := pdwCLI()
	if cli == "" {
		t.Log("no pdw CLI (INTELLIGENCE_TEST_PDW_CLI or PATH): the startup read through the real CLI is not run here")
	} else {
		code, out := g.pdwRun(cli, runs["granted"], "call", "skills__skill_read", "--output", "text", "--data", startHereCall)
		if code != 0 || !strings.Contains(out, "# Start here") || !strings.Contains(out, "End of start-here.") || strings.HasPrefix(strings.TrimSpace(out), "{") {
			t.Fatalf("the granted run's pdw call skills__skill_read --output text: exit %d: %s", code, out)
		}
		t.Logf("pdw call skills__skill_read --output text through the granted run's route: exit 0, %d bytes, ends with the closing line", len(out))
		if code, out := g.pdwRun(cli, runs["granted"], "list", "skills"); code != 0 || !strings.Contains(out, "skills__skill_read") {
			t.Fatalf("the granted run's pdw list: exit %d: %s", code, out)
		}
	}

	// Pending: refused as approval pending until the owner approves PDW for the run; the CLI says
	// so and exits 1.
	if code, body, typ := g.pdwCall(runs["pending"], "skills__skill_read", startHereCall); code != http.StatusForbidden || typ != "intelligence_approval_pending" {
		t.Fatalf("the pending run's start-here read: %d %s %s", code, typ, body)
	}
	if cli != "" {
		if code, out := g.pdwRun(cli, runs["pending"], "call", "skills__skill_read", "--output", "text", "--data", startHereCall); code != 1 || !strings.Contains(out, "intelligence_approval_pending") {
			t.Fatalf("the pending run's pdw call: exit %d: %s", code, out)
		}
	}
	decide := func(run string, approve bool) {
		t.Helper()
		var id string
		if err := g.d.Owner.QueryRow(ctx, `SELECT id::text FROM secret_approvals WHERE run_id = $1 AND status = 'pending'`, run).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := ch.admin.DecideApproval(ctx, acct, "owner", id, approve); err != nil {
			t.Fatal(err)
		}
	}
	decide(runs["pending"], true)
	if code, body, _ := g.pdwCall(runs["pending"], "skills__skill_read", startHereCall); code != http.StatusOK || !strings.Contains(body, "End of start-here.") {
		t.Fatalf("the approved run's start-here read: %d %s", code, body)
	}
	if cli != "" {
		if code, out := g.pdwRun(cli, runs["pending"], "call", "skills__skill_read", "--output", "text", "--data", startHereCall); code != 0 || !strings.Contains(out, "End of start-here.") {
			t.Fatalf("the approved run's pdw call: exit %d: %s", code, out)
		}
	}

	// Denied: refused, and not as pending.
	if code, _, typ := g.pdwCall(runs["denied"], "skills__skill_read", startHereCall); typ != "intelligence_approval_pending" {
		t.Fatalf("before the owner decides, the denied run's read: %d %s", code, typ)
	}
	decide(runs["denied"], false)
	if code, body, typ := g.pdwCall(runs["denied"], "skills__skill_read", startHereCall); code != http.StatusForbidden || typ != "intelligence_forbidden" ||
		!strings.Contains(body, "denied") {
		t.Fatalf("the denied run's start-here read: %d %s %s", code, typ, body)
	}
	if cli != "" {
		if code, out := g.pdwRun(cli, runs["denied"], "call", "skills__skill_read", "--output", "text", "--data", startHereCall); code != 1 ||
			!strings.Contains(out, "intelligence_forbidden") || strings.Contains(out, "intelligence_approval_pending") {
			t.Fatalf("the denied run's pdw call: exit %d: %s", code, out)
		}
	}

	// Missing: another workflow's grant reaches no other run.
	if code, body, typ := g.pdwCall(runs["missing"], "skills__skill_read", startHereCall); code != http.StatusForbidden || typ != "intelligence_forbidden" ||
		!strings.Contains(body, "not granted") {
		t.Fatalf("the ungranted run's start-here read: %d %s %s", code, typ, body)
	}

	// Opted out: no pdw route, no pdw, no reminder, nothing requested. The ssh route stays: it is
	// only a place to ask, and each session still needs the owner's SSH grant for the run.
	env := g.agentEnv(runs["out"])
	for k := range env {
		if strings.HasPrefix(k, "PDW_") {
			t.Fatalf("the opted-out run's agents have %s", k)
		}
	}
	if _, err := os.Stat(filepath.Join(g.runHome(runs["out"]), ".claude", "CLAUDE.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the opted-out run's agents got the PDW startup reminder: %v", err)
	}
	if a := g.createArgs(runs["out"]); strings.Join(a.Routes, ",") != "ssh,git" {
		t.Fatalf("the opted-out run's routes: %v, want ssh alone", a.Routes)
	}
	if n := g.count(`SELECT count(*) FROM secret_requests WHERE run_id = $1`, runs["out"]); n != 0 {
		t.Fatalf("the opted-out run requested %d secrets", n)
	}

	// PDW answered only the granted and approved runs, each through a child of its own, named
	// for the run: never the denied, ungranted or opted-out ones.
	seen := map[string]bool{}
	for _, c := range ch.pdw.answered() {
		tool, child, _ := strings.Cut(c, " ")
		switch {
		case strings.HasPrefix(child, "intelligence-run-"+runs["granted"]+"-"):
			seen["granted "+tool] = true
		case strings.HasPrefix(child, "intelligence-run-"+runs["pending"]+"-"):
			seen["pending "+tool] = true
		default:
			t.Fatalf("PDW answered %s for another run", c)
		}
	}
	for _, want := range []string{"granted list", "granted skills__skill_read",
		"granted intelligence__readme", "granted intelligence__schema_overview", "granted intelligence__describe_table", "granted intelligence__query", "pending skills__skill_read"} {
		if !seen[want] {
			t.Fatalf("PDW never answered the %s call: %v", want, ch.pdw.answered())
		}
	}
	for tool := range seen {
		for _, refused := range []string{"propose_mutation", "suggest_model", "readme_x", "connection_call"} {
			if strings.HasSuffix(tool, " "+refused) || strings.HasSuffix(tool, "__"+refused) {
				t.Fatalf("PDW answered the refused %s", tool)
			}
		}
	}
	// The owner's grants are as they set them: the runs granted nothing.
	if after := g.grantsOf(); strings.Join(after, "|") != strings.Join(before, "|") {
		t.Fatalf("grants changed from %v to %v", before, after)
	}
}
