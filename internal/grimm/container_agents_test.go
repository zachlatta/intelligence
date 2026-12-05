package grimm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// placedContainer is a container session placed on host-1, whose run_container_create the host
// has not answered yet.
func (r *rig) placedContainer() (string, cmd) {
	r.t.Helper()
	r.containerHost()
	r.s.ContainerRuntime = true
	ctx := r.t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Repo: "https://github.com/acme/app", Runtime: "container", Title: "In a box"})
	if err != nil {
		r.t.Fatal(err)
	}
	sched := &scheduler.Scheduler{DB: r.d.Owner, Now: r.clock, Logf: r.t.Logf, LaunchSession: r.s.LaunchContainer}
	if err := sched.Pass(ctx); err != nil {
		r.t.Fatal(err)
	}
	return id, r.take(hostclient.RunContainerCreateKind)
}

// inContainer checks that c goes to the session's container's own Paseo daemon.
func inContainer(t *testing.T, c cmd, id string) {
	t.Helper()
	if c.Args[hostclient.RunContainerArg] != id {
		t.Fatalf("%s does not name the session's container: %+v", c.Kind, c.Args)
	}
}

// containerReady is a placed container session whose container is up, whose workspace is made in
// it, and whose manager runs there as agent "cmgr".
func (r *rig) containerReady() string {
	r.t.Helper()
	id, create := r.placedContainer()
	r.succeed(create, `{}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateWorkspaceKind), `{"workspaceId":"cws-1"}`)
	r.reconcile(id)
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"cmgr"}`)
	r.reconcile(id)
	r.setContainerAgent("cmgr", "running")
	return id
}

// setContainerAgent reports agent id (in the container's workspace) with status, as the host
// reports its session containers' agents beside its own.
func (r *rig) setContainerAgent(id, status string) {
	r.mu.Lock()
	found := false
	for i := range r.agents {
		if r.agents[i].ID == id {
			r.agents[i].Status, found = status, true
		}
	}
	if !found {
		r.agents = append(r.agents, hostclient.Agent{ID: id, WorkspaceID: "cws-1", Provider: "claude", Status: status, Cwd: "/work/app", CreatedAt: time.Now()})
	}
	r.mu.Unlock()
	r.report()
}

// The supervisor waits for the session's container, then makes its workspace and starts its
// manager in the container's Paseo daemon; the human's messages wait for it and then go there.
func TestAContainerSessionStartsItsManagerInItsContainer(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, create := r.placedContainer()
	if create.Args["providers"] == nil {
		t.Errorf("the container's gateway gets no providers: %+v", create.Args)
	}
	if _, err := r.s.Post(ctx, r.acct, id, "Build the CSV tool"); err != nil {
		t.Fatal(err)
	}
	// Until the container is up, nothing goes to it: the message waits.
	if _, err := r.s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("commands before the container is up: %+v", cs)
	}
	r.succeed(create, `{}`)
	hosts, err := r.s.Pass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0] != "host-1" {
		t.Errorf("pass hosts %v", hosts)
	}
	ws := r.take(hostclient.CreateWorkspaceKind)
	inContainer(t, ws, id)
	if ws.Args["cwd"] != "/work/app" || ws.Args["worktree"] != nil || ws.Args["branch"] != nil {
		t.Fatalf("create_workspace %+v: want the container's checkout, no host worktree", ws.Args)
	}
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("other commands before the workspace: %+v", cs)
	}
	r.succeed(ws, `{"workspaceId":"cws-1"}`)
	r.reconcile(id)
	if got := r.one(`SELECT workspace_id FROM grimm_sessions WHERE id = $1`, id); got != "cws-1" {
		t.Fatalf("workspace %v", got)
	}
	mgr := r.take(hostclient.CreateAgentKind)
	inContainer(t, mgr, id)
	labels, _ := mgr.Args["labels"].(map[string]any)
	if mgr.Args["workspaceId"] != "cws-1" || labels[SessionLabel] != id || labels[RoleLabel] != "manager" {
		t.Fatalf("manager create_agent %+v", mgr.Args)
	}
	if mgr.Args["login"] != nil {
		t.Errorf("a container's agents use its gateway's logins, not a host login: %+v", mgr.Args)
	}
	if p, _ := mgr.Args["prompt"].(string); !strings.Contains(p, "Build the CSV tool") {
		t.Errorf("the waiting message is not in the manager's first prompt")
	}
	r.succeed(mgr, `{"agentId":"cmgr"}`)
	r.reconcile(id)
	if got := r.one(`SELECT status FROM grimm_managers WHERE session_id = $1 AND agent_id = 'cmgr'`, id); got != "live" {
		t.Fatalf("manager %v", got)
	}
	r.setContainerAgent("cmgr", "running")

	// The next message goes to the manager in the container.
	if _, err := r.s.Post(ctx, r.acct, id, "Also add a --json flag"); err != nil {
		t.Fatal(err)
	}
	send := r.take(hostclient.SendMessageKind)
	inContainer(t, send, id)
	if send.Args["agentId"] != "cmgr" || send.Args["text"] != "Also add a --json flag" {
		t.Fatalf("send_message %+v", send.Args)
	}
	// The host runs every one of these (ParseCommand takes runContainer for them).
	for _, c := range []cmd{ws, mgr, send} {
		b, _ := json.Marshal(c.Args)
		if _, err := hostclient.ParseCommand(c.Kind, b); err != nil {
			t.Errorf("the host refuses %s: %v", c.Kind, err)
		}
	}
}

// The manager hires workers in the container; their lifecycle (started, running, finished,
// stopped, archived) is followed from what the host reports, and every command goes there.
func TestAContainerSessionsWorkersLiveInItsContainer(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.freeze()
	ctx := t.Context()
	id := r.containerReady()

	// The container's agent socket names the session: its own agents may call, for it only.
	if err := r.s.SandboxAllows(ctx, r.acct, "host-1", id, "cmgr", "", true); err != nil {
		t.Fatalf("the session's manager through its container's socket: %v", err)
	}
	if err := r.s.SandboxAllows(ctx, r.acct, "host-1", "0123abcd-0000-4000-8000-000000000009", "cmgr", "", true); err == nil {
		t.Fatal("the manager was let in for another session")
	}

	// The manager hires through `intelligence grimm`, from the container, as its own agent.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "cmgr", Call{Verb: "hire", Name: "athena", Text: "write the parser"}); err != nil {
		t.Fatal(err)
	}
	hire := r.take(hostclient.CreateAgentKind)
	inContainer(t, hire, id)
	labels, _ := hire.Args["labels"].(map[string]any)
	if hire.Args["workspaceId"] != "cws-1" || labels[NameLabel] != "athena" || hire.Args["login"] != nil {
		t.Fatalf("worker create_agent %+v", hire.Args)
	}
	r.succeed(hire, `{"agentId":"cw1"}`)
	r.reconcile(id)
	if got := r.one(`SELECT concat_ws('|', status, agent_id, host) FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, id); got != "running|cw1|host-1" {
		t.Fatalf("worker %v", got)
	}
	r.setContainerAgent("cw1", "running")
	r.reconcile(id)
	if err := r.reg.StoreTranscript(ctx, hostclient.TranscriptBatch{Host: "host-1", AgentID: "cw1", Epoch: "e", Replace: true,
		Entries: []hostclient.TranscriptEntry{{SeqStart: 1, SeqEnd: 1, Item: json.RawMessage(`{"type":"assistant_message","text":"Parser done, 9 tests pass."}`)}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.setContainerAgent("cw1", "idle")
	r.reconcile(id)
	if got := r.one(`SELECT status FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, id); got != "idle" {
		t.Fatalf("finished worker %v", got)
	}
	if n := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND worker = 'athena' AND detail LIKE '%Parser done%'`, id); n != int64(1) {
		t.Fatalf("%v wakeups with the worker's reply", n)
	}
	// Its news reaches the manager in the container.
	r.later(time.Minute)
	r.setContainerAgent("cmgr", "idle")
	r.reconcile(id)
	var news []cmd
	for _, c := range r.commands() {
		if c.Kind == hostclient.SendMessageKind && c.Args["agentId"] == "cmgr" {
			news = append(news, c)
		}
	}
	if len(news) == 0 {
		t.Fatalf("the manager never heard of the finished worker: %+v", r.commands())
	}
	for _, c := range news {
		inContainer(t, c, id)
		r.exec(`UPDATE commands SET status = 'sent' WHERE id = $1`, c.ID)
	}

	// Telling, stopping and archiving it go to the container too.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "cmgr", Call{Verb: "say", Args: []string{"athena"}, Text: "add a fuzz test"}); err != nil {
		t.Fatal(err)
	}
	inContainer(t, r.take(hostclient.SendMessageKind), id)
	if _, err := r.s.StopWorker(ctx, r.acct, id, "athena"); err != nil {
		t.Fatal(err)
	}
	inContainer(t, r.take(hostclient.CancelAgentKind), id)
	if _, err := r.s.ArchiveWorkers(ctx, r.acct, id, "athena"); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.commands() {
		inContainer(t, c, id)
	}
	if got := r.one(`SELECT status FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, id); got != "archived" {
		t.Fatalf("archived worker %v", got)
	}
}

// An agent missing from the host's report is resumed in the container (refresh_agent there),
// and its live log is watched there.
func TestAContainerSessionResumesAndWatchesInItsContainer(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.containerReady()
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Name: "hermes", Task: "write docs"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"cw2"}`)
	r.reconcile(id)
	r.setContainerAgent("cw2", "running")
	if err := r.s.WatchWorker(ctx, r.acct, id, "hermes", true); err != nil {
		t.Fatal(err)
	}
	watch := r.take(hostclient.WatchAgentKind)
	inContainer(t, watch, id)
	// The manager drops out of the report: it is resumed in the container, not on the host.
	r.mu.Lock()
	r.agents = r.agents[1:] // cmgr was first
	r.mu.Unlock()
	r.report()
	r.later(time.Minute)
	r.reconcile(id)
	refresh := r.take(hostclient.RefreshAgentKind)
	inContainer(t, refresh, id)
	if refresh.Args["agentId"] != "cmgr" {
		t.Fatalf("refresh_agent %+v", refresh.Args)
	}
	for _, c := range []cmd{watch, refresh} {
		b, _ := json.Marshal(c.Args)
		if _, err := hostclient.ParseCommand(c.Kind, b); err != nil {
			t.Errorf("the host refuses %s: %v", c.Kind, err)
		}
	}
}

// A container placed again (its host was lost) starts with a new workspace and manager: the old
// manager and workers went with the old container, and the new manager gets the session's context.
func TestAContainerSessionPlacedAgainRebuildsItsTeam(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.containerReady()
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Name: "athena", Task: "write the parser"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"cw1"}`)
	r.reconcile(id)

	// The host is lost: the session waits, with no host, and nothing is sent anywhere.
	r.exec(`UPDATE grimm_session_placements SET host = NULL, losses = losses + 1, lost_host = 'host-1' WHERE session_id = $1`, id)
	r.exec(`UPDATE grimm_sessions SET host = '' WHERE id = $1`, id)
	if _, err := r.s.Post(ctx, r.acct, id, "Are you there?"); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("commands while the session has no host: %+v", cs)
	}

	// Placed again on the next generation.
	err := pgx.BeginFunc(ctx, r.d.Owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE grimm_session_placements SET host = 'host-1', generation = 1 WHERE session_id = $1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET host = 'host-1' WHERE id = $1`, id); err != nil {
			return err
		}
		return r.s.LaunchContainer(ctx, tx, scheduler.SessionPlacement{SessionID: id, AccountID: r.acct, Pool: "default", Host: "host-1",
			CPUs: 1, Mem: 4 << 30, Generation: 1, LostHost: "host-1"})
	})
	if err != nil {
		t.Fatal(err)
	}
	create := r.take(hostclient.RunContainerCreateKind)
	if create.Args["generation"] != float64(1) {
		t.Fatalf("create %+v", create.Args)
	}
	if got := r.one(`SELECT concat_ws('|', workspace_id, workspace_command_id IS NULL, needs_context_rebuild) FROM grimm_sessions WHERE id = $1`, id); got != "|t|t" {
		t.Fatalf("session after placing again %v", got)
	}
	if got := r.one(`SELECT string_agg(status, ',' ORDER BY epoch) FROM grimm_managers WHERE session_id = $1`, id); got != "ended" {
		t.Fatalf("managers %v", got)
	}
	if got := r.one(`SELECT concat_ws('|', status, archive_reason) FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, id); got != "archived|gone" {
		t.Fatalf("worker %v", got)
	}
	// The old generation's create having succeeded does not make the new container ready.
	r.reconcile(id)
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("commands before the new container is up: %+v", cs)
	}
	r.succeed(create, `{}`)
	r.reconcile(id)
	ws := r.take(hostclient.CreateWorkspaceKind)
	inContainer(t, ws, id)
	r.succeed(ws, `{"workspaceId":"cws-2"}`)
	r.reconcile(id)
	mgr := r.take(hostclient.CreateAgentKind)
	inContainer(t, mgr, id)
	p, _ := mgr.Args["prompt"].(string)
	if mgr.Args["workspaceId"] != "cws-2" || !strings.Contains(p, "Are you there?") || !strings.Contains(p, "athena") {
		t.Fatalf("new manager %+v", mgr.Args)
	}
}

// Ending a container session ends its manager and workers on record; removing the container
// stops them, so no Paseo command is sent.
func TestEndingAContainerSessionEndsItsTeam(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.containerReady()
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Name: "athena", Task: "write the parser"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take(hostclient.CreateAgentKind), `{"agentId":"cw1"}`)
	r.reconcile(id)
	if err := r.s.ArchiveSession(ctx, r.acct, id, true); err != nil {
		t.Fatal(err)
	}
	r.take(hostclient.RunContainerRemoveKind)
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("commands %+v", cs)
	}
	if got := r.one(`SELECT count(*) FROM grimm_managers WHERE session_id = $1 AND status IN ('starting', 'live')`, id); got != int64(0) {
		t.Errorf("%v managers still live", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_workers WHERE session_id = $1 AND status IN ('starting', 'running', 'idle')`, id); got != int64(0) {
		t.Errorf("%v workers still live", got)
	}
}
