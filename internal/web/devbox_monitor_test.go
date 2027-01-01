package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// devboxMonitorFixture is a server with devboxes on and one box of the fixture's account,
// ordered and installing.
type devboxMonitorFixture struct {
	h    *testServer
	d    dbtest.DB
	rec  *devbox.Reconciler
	inst devbox.Instance
}

func newDevboxMonitorFixture(t *testing.T) *devboxMonitorFixture {
	t.Helper()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	fake.SetCreateHook(func(ctx context.Context, req devbox.CreateReq) error {
		req.OnStep(ctx, devbox.StepOrder, "ordering a 64 GiB auction server")
		req.OnStep(ctx, devbox.StepRobotReady, "ordered listing 1000006")
		if err := req.OnOrdered(ctx, devbox.InstanceRef{ProviderInstanceID: "2300101", IP: "192.0.2.10"}); err != nil {
			return err
		}
		req.OnStep(ctx, devbox.StepRescue, "server 2300101 delivered")
		req.OnStep(ctx, devbox.StepInstall, "installing image abcdef123456")
		return nil
	})
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 40}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.DevboxReconciler = rec })
	inst, err := rec.Provision(context.Background(), h.acct.ID, "devbox-20261202-mon001",
		devbox.Spec{Provider: fake.Name(), CPUs: 16, RAMGiB: 64, HourlyUSD: 0.25, MonthlyUSD: 150}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return &devboxMonitorFixture{h: h, d: d, rec: rec, inst: inst}
}

func (f *devboxMonitorFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.d.Owner.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *devboxMonitorFixture) passReadiness(t *testing.T) {
	t.Helper()
	provs := `[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5"}]},{"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon","thinking":["medium","high"]}]}]`
	projs := `[{"id":"p-1","name":"app","kind":"git","directory":"/w/app"}]`
	f.exec(t, `UPDATE hosts SET providers = $2::jsonb, projects = $3::jsonb WHERE name = $1`, f.inst.HostName, provs, projs)
	rep, _ := json.Marshal(hostclient.CommandResult{
		Readiness: &hostclient.ReadinessReport{
			OK:        true,
			CheckedAt: time.Now().UTC(),
			Checks: []hostclient.ReadinessCheck{
				{Name: "paseo", OK: true},
				{Name: "providers", OK: true},
				{Name: "repositories", OK: true},
				{Name: "git", OK: true},
			},
		},
	})
	f.exec(t, `UPDATE commands SET status = 'succeeded', result = $2::jsonb, finished_at = now()
		WHERE host = $1 AND kind = 'devbox_check_readiness' AND status IN ('queued', 'sent', 'running')`, f.inst.HostName, string(rep))
	if err := f.rec.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func decodeDevboxes(t *testing.T, body []byte) devboxesPayload {
	t.Helper()
	var p devboxesPayload
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return p
}

func TestDevboxesAPIShowsTheBoxLive(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	h, host := f.h, f.inst.HostName

	if w := get(t, anon(h), "/api/devboxes", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d, want 401", w.Code)
	}

	w := get(t, h, "/api/devboxes", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/devboxes = %d %s", w.Code, w.Body.String())
	}
	p := decodeDevboxes(t, w.Body.Bytes())
	if !p.Configured || p.MonthBudgetUSD != 40 || p.MonthSpentUSD != 0.25 || len(p.Boxes) != 1 {
		t.Fatalf("payload = %+v", p)
	}
	b := p.Boxes[0]
	if b.HostName != host || b.State != "bootstrapping" || b.Step != devbox.StepInstall || b.StepAt == nil || !b.Active ||
		b.HourlyUSD != 0.25 || b.SpendCapUSD != devbox.DefaultBoxSpendCapUSD || b.IdleTimeoutMin != 60 {
		t.Fatalf("box = %+v", b)
	}
	var steps []string
	for _, e := range b.Events {
		steps = append(steps, e.State+"/"+e.Step)
	}
	if want := []string{"provisioning/", "provisioning/order", "provisioning/robot_ready", "bootstrapping/", "bootstrapping/rescue", "bootstrapping/install"}; !slices.Equal(steps, want) {
		t.Errorf("events = %v, want %v", steps, want)
	}
	if b.Events[5].Detail != "installing image abcdef123456" {
		t.Errorf("install detail = %q", b.Events[5].Detail)
	}

	// It joins, reports a minute and takes a run.
	now := time.Now().UTC().Truncate(time.Minute)
	f.exec(t, `UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = now() WHERE name = $1`, host)
	f.exec(t, `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ($1, $2, 12, 16, 37.5, 3.25, 68719476736, 51539607552)`, host, now.Add(-time.Minute))
	var wf string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'Task', 1, now(), now()) RETURNING id`, h.acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"trigger":"task"}', now())`, wf, h.acct.ID)
	var run string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES ($1, $2, 1, $3, 'Fix the flaky test', 'x', 'running', now(), now()) RETURNING id`, h.acct.ID, wf, host).Scan(&run); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind) VALUES ($1, $2, now(), 'primary-1', $3, 'burst')`, run, h.acct.ID, host)
	if err := f.rec.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	// First reconcile transitions bootstrapping -> verifying and queues readiness check.
	f.passReadiness(t)

	b = decodeDevboxes(t, get(t, h, "/api/devboxes", nil).Body.Bytes()).Boxes[0]
	if b.State != "ready" || !b.Online || b.ReadyAt == nil || b.ReadinessJSON == nil || !b.ReadinessJSON.OK || b.CPUs != 16 || b.CPUAvgPct == nil || *b.CPUAvgPct != 37.5 ||
		b.Load1 == nil || *b.Load1 != 3.25 || b.MemUsedPct == nil || *b.MemUsedPct != 25 || b.MemTotal != 68719476736 {
		t.Fatalf("ready box = %+v", b)
	}
	if b.ActiveRuns != 1 || len(b.Runs) != 1 || b.Runs[0].ID != run || b.Runs[0].Title != "Fix the flaky test" || b.Runs[0].Status != "running" {
		t.Errorf("runs = %d %+v", b.ActiveRuns, b.Runs)
	}
	if b.BurstMoves != 1 || len(b.BurstRuns) != 1 || b.BurstRuns[0].FromHost != "primary-1" {
		t.Errorf("burst runs = %d %+v", b.BurstMoves, b.BurstRuns)
	}

	// Another account sees none of it, by the API or by SQL.
	bob := sessionFor(t, h.store, extraAccountFor(t, h, "bob"))
	w = call(t, anon(h), http.MethodGet, "/api/devboxes", "", nil, bob)
	if p := decodeDevboxes(t, w.Body.Bytes()); len(p.Boxes) != 0 || p.MonthSpentUSD != 0 {
		t.Errorf("bob sees %+v", p)
	}
}

func TestDevboxesAPIWithoutDevboxesShowsPastBoxesOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	p := decodeDevboxes(t, get(t, h, "/api/devboxes", nil).Body.Bytes())
	if p.Configured || p.MonthBudgetUSD != 0 || p.Boxes == nil || len(p.Boxes) != 0 {
		t.Errorf("payload = %+v", p)
	}
}

func TestDevboxesStreamPushesEachChange(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	h, host := f.h, f.inst.HostName
	ensureChanges(h)
	h.srv.changes.Ready(t.Context())
	srv := httptest.NewServer(h)
	defer srv.Close()

	if w := get(t, anon(h), "/api/devboxes/stream", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d, want 401", w.Code)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/devboxes/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(h.cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	br := bufio.NewReader(resp.Body)
	next := func(want string) devboxView {
		t.Helper()
		ev := readSSEEvent(t, br, 10*time.Second)
		if ev.Event != "devboxes" {
			t.Fatalf("event %q, want devboxes", ev.Event)
		}
		p := decodeDevboxes(t, []byte(ev.Data))
		if len(p.Boxes) != 1 || p.Boxes[0].State != want {
			t.Fatalf("pushed %+v, want one box %s", p.Boxes, want)
		}
		return p.Boxes[0]
	}
	if b := next("bootstrapping"); b.Step != devbox.StepInstall {
		t.Fatalf("first event step %q", b.Step)
	}

	// The reconciler moves it to verifying once it joins, then ready once readiness passes.
	f.exec(t, `UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = now() WHERE name = $1`, host)
	start := time.Now()
	if err := f.rec.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	next("verifying")
	f.passReadiness(t)
	next("ready")
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("ready took %s to arrive", d)
	}

	// A resource report from the box is pushed too.
	f.exec(t, `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ($1, date_trunc('minute', now()), 12, 16, 81, 9.5, 1000, 500)`, host)
	f.exec(t, `SELECT pg_notify('fleet', 'hostres:' || $1)`, host)
	if b := next("ready"); b.CPUAvgPct == nil || *b.CPUAvgPct != 81 {
		t.Fatalf("after a resource report: %+v", b)
	}

	// Teardown, step by step, ends deleted.
	f.exec(t, `UPDATE devbox_instances SET state = 'draining' WHERE id = $1`, f.inst.ID)
	next("draining")
	f.exec(t, `UPDATE devbox_instances SET state = 'wiping', wiping_started_at = now(), delete_reason = 'idle' WHERE id = $1`, f.inst.ID)
	next("wiping")
}

// /hosts has the Devboxes section above Machines, and marks ephemeral and draining hosts in the tree.
func TestHostsPageShowsDevboxesAndEphemeralBadges(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	host := f.inst.HostName
	body := get(t, f.h, "/hosts", nil).Body.String()
	sec, machines := strings.Index(body, `id="devboxes"`), strings.Index(body, `Machines</h2>`)
	if sec < 0 || machines < 0 || sec > machines {
		t.Fatalf("Devboxes section at %d, Machines at %d: want the section first", sec, machines)
	}
	if !strings.Contains(body, `data-devboxes-configured="true"`) {
		t.Error("the section does not say devboxes are on")
	}
	tree := body[strings.Index(body, `id="host-`+host+`"`):]
	tree = tree[:strings.Index(tree, "</summary>")]
	if !strings.Contains(tree, `class="badge ephemeral"`) || strings.Contains(tree, `class="badge orange draining"`) {
		t.Errorf("summary of an ephemeral host: %s", tree)
	}
	f.exec(t, `UPDATE hosts SET lifecycle = 'draining' WHERE name = $1`, host)
	body = get(t, f.h, "/hosts", nil).Body.String()
	tree = body[strings.Index(body, `id="host-`+host+`"`):]
	tree = tree[:strings.Index(tree, "</summary>")]
	if !strings.Contains(tree, `class="badge orange draining"`) || !strings.Contains(tree, `href="#devboxes"`) {
		t.Errorf("summary of a draining host: %s", tree)
	}
	if other := body[strings.Index(body, `Machines</h2>`):]; strings.Count(other, `class="badge ephemeral"`) != 1 {
		t.Errorf("ephemeral badges: %d, want 1", strings.Count(other, `class="badge ephemeral"`))
	}
}

// A pending burst devbox proposal is in the Devboxes payload (GET /api/devboxes and its stream),
// with what it would cost and why, so /hosts#devboxes can approve or deny it; a decided one is not.
func TestDevboxesAPIListsPendingProposals(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 40}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	propRec := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"repos":[{"repo":"acme/one"}],"reason":"a test"}`, sameOriginFetch)
	if propRec.Code != http.StatusOK {
		t.Fatalf("propose: %d %s", propRec.Code, propRec.Body)
	}
	var prop proposeDevboxResponse
	if err := json.Unmarshal(propRec.Body.Bytes(), &prop); err != nil {
		t.Fatal(err)
	}
	read := func() devboxesPayload {
		t.Helper()
		r := call(t, h, http.MethodGet, "/api/devboxes", "", nil)
		if r.Code != http.StatusOK {
			t.Fatalf("GET /api/devboxes: %d %s", r.Code, r.Body)
		}
		var p devboxesPayload
		if err := json.Unmarshal(r.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := read()
	if len(p.Proposals) != 1 {
		t.Fatalf("proposals = %+v, want the pending one", p.Proposals)
	}
	got := p.Proposals[0]
	if got.ID != prop.ProposalID || got.Provider != fake.Name() || got.HourlyUSD != fake.DefaultSpec.HourlyUSD ||
		got.Spec.CPUs != fake.DefaultSpec.CPUs || got.Spec.RAMGiB != fake.DefaultSpec.RAMGiB ||
		!strings.Contains(got.TriggerReason, "Proposed by") || got.ExpiresAt == "" ||
		len(got.Repos) != 1 || got.Repos[0].Repo != "acme/one" {
		t.Fatalf("proposal = %+v", got)
	}
	if r := call(t, h, http.MethodPost, "/api/devbox/proposals/"+prop.ProposalID+"/deny", `{}`, sameOriginFetch); r.Code != http.StatusNoContent {
		t.Fatalf("deny: %d %s", r.Code, r.Body)
	}
	if p := read(); len(p.Proposals) != 0 {
		t.Fatalf("a denied proposal is still listed: %+v", p.Proposals)
	}
}
