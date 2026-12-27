package paseo_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const token = "tok_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func dial(t *testing.T, f *paseotest.Daemon) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, Target{URL: f.URL(), Token: token, ClientID: "intelligence-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func ctx5(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestHelloAsksOnlyForWhatItSubscribesTo(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if info := c.Info(); info.ServerID != "srv_test" || info.Hostname != "host-1" || info.Version != "0.15.3" {
		t.Errorf("server info = %+v", info)
	}
	h := f.Hellos()[0]
	if h["protocolVersion"] != float64(1) || h["clientId"] != "intelligence-test" || h["clientType"] != "cli" {
		t.Errorf("hello = %v", h)
	}
	caps, _ := h["capabilities"].(map[string]any)
	// without these the daemon streams every running agent's whole timeline to the client
	for _, k := range []string{"selective_agent_timeline", "owned_subscriptions", "explicit_event_subscriptions", "hello_rejection"} {
		if caps[k] != true {
			t.Errorf("hello capability %s = %v, want true", k, caps[k])
		}
	}
}

func TestWrongTokenIsAnAuthError(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	_, err := Dial(ctx5(t), Target{URL: f.URL(), Token: "wrong", ClientID: "x"})
	if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "incorrect_password") {
		t.Fatalf("err = %v, want ErrRejected naming the reason", err)
	}
}

func TestDaemonStatus(t *testing.T) {
	t.Parallel()
	c := dial(t, paseotest.New(t, token))
	s, err := c.DaemonStatus(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if s.Version != "0.15.3" || s.PID != 42 || s.Listen != "0.0.0.0:6767" || s.StartedAt.IsZero() || len(s.Providers) != 2 {
		t.Fatalf("status = %+v", s)
	}
	if p := s.Providers[1]; p.Provider != "pi" || p.Available || p.Error != "not installed" {
		t.Errorf("provider = %+v", p)
	}
}

func TestRPCErrorsComeBackAsErrors(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.FailStatus("status exploded")
	c := dial(t, f)
	if _, err := c.DaemonStatus(ctx5(t)); err == nil || !strings.Contains(err.Error(), "status exploded") {
		t.Fatalf("err = %v", err)
	}
}

func TestRequestsTimeOutWithTheirContext(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.Silence()
	c := dial(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.DaemonStatus(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's deadline", err)
	}
}

func TestAgentsReadsEveryPageAndSubscribes(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	var snaps []map[string]any
	for i := range 450 {
		snaps = append(snaps, paseotest.Agent(fmt.Sprintf("a%03d", i), "w1", "idle"))
	}
	f.SetAgents(snaps...)
	c := dial(t, f)
	agents, err := c.Agents(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 450 || agents[449].ID != "a449" {
		t.Fatalf("got %d agents", len(agents))
	}
	reqs := f.Requests("fetch_agents_request")
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3 pages of 200", len(reqs))
	}
	if _, ok := reqs[0]["subscribe"]; !ok {
		t.Errorf("first page does not subscribe to agent updates")
	}
	for _, r := range reqs[1:] {
		if _, ok := r["subscribe"]; ok {
			t.Errorf("later pages must not open more subscriptions")
		}
	}
}

// archivedAgent is a synthetic agent snapshot the daemon archived.
func archivedAgent(id string) map[string]any {
	a := paseotest.Agent(id, "w1", "closed")
	a["archivedAt"] = "2026-11-08T12:00:00.000Z"
	return a
}

// TestAgentsWithArchivedAsksEveryPageForArchivedAgents: the daemon lists archived agents only on a
// page whose own filter asks for them, so the inclusive read asks on every page, and an archived
// agent on a later page is read too.
func TestAgentsWithArchivedAsksEveryPageForArchivedAgents(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	var snaps []map[string]any
	archived := map[string]bool{}
	for i := range 450 {
		id := fmt.Sprintf("a%03d", i)
		if i == 7 || i == 230 || i == 440 { // one on each page
			snaps = append(snaps, archivedAgent(id))
			archived[id] = true
		} else {
			snaps = append(snaps, paseotest.Agent(id, "w1", "idle"))
		}
	}
	f.SetAgents(snaps...)
	c := dial(t, f)
	agents, err := c.AgentsWithArchived(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 450 {
		t.Fatalf("got %d agents, want all 450, archived ones included", len(agents))
	}
	for _, a := range agents {
		if archived[a.ID] != !a.ArchivedAt.IsZero() {
			t.Errorf("agent %s archivedAt %v", a.ID, a.ArchivedAt)
		}
	}
	reqs := f.Requests("fetch_agents_request")
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3 pages of 200", len(reqs))
	}
	for i, r := range reqs {
		filter, _ := r["filter"].(map[string]any)
		if filter["includeArchived"] != true || len(filter) != 1 {
			t.Errorf("page %d filter = %v, want includeArchived alone", i+1, r["filter"])
		}
		// The read opens no subscription: a subscription takes its request's filter, and one that
		// includes archived agents would send an archived agent as an update, not a removal.
		if _, ok := r["subscribe"]; ok {
			t.Errorf("page %d of the inclusive read subscribes to agent updates", i+1)
		}
	}
}

// TestAgentsWithArchivedKeepsAWorkerArchivedBetweenSamples: a short-lived worker that started
// and was archived between two reads is still read by the second, with its session.
func TestAgentsWithArchivedKeepsAWorkerArchivedBetweenSamples(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	worker := paseotest.Agent("worker-1", "w1", "running")
	worker["persistence"] = map[string]any{"sessionId": "11111111-1111-4111-8111-111111111111"}
	f.SetAgents(paseotest.Agent("orch-1", "w1", "running"), worker)
	c := dial(t, f)
	ctx := ctx5(t)
	if err := c.ArchiveAgent(ctx, "worker-1"); err != nil {
		t.Fatal(err)
	}
	agents, err := c.AgentsWithArchived(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range agents {
		got = append(got, fmt.Sprintf("%s %s %v", a.ID, a.SessionID(), !a.ArchivedAt.IsZero()))
	}
	if strings.Join(got, ",") != "orch-1  false,worker-1 11111111-1111-4111-8111-111111111111 true" {
		t.Errorf("agents = %q", got)
	}
}

// TestAgentsListsOnlyUnarchivedAgents: ordinary discovery is unchanged. It asks for no archived
// agents, keeps none the daemon sends anyway, and its first page subscribes as before.
func TestAgentsListsOnlyUnarchivedAgents(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetAgents(paseotest.Agent("a1", "w1", "idle"), archivedAgent("a2"))
	c := dial(t, f)
	agents, err := c.Agents(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].ID != "a1" {
		t.Fatalf("agents = %+v", agents)
	}
	reqs := f.Requests("fetch_agents_request")
	if _, ok := reqs[0]["filter"]; ok {
		t.Errorf("ordinary discovery sent a filter: %v", reqs[0]["filter"])
	}
	if _, ok := reqs[0]["subscribe"]; !ok {
		t.Errorf("ordinary discovery no longer subscribes")
	}
}

// TestHasAgentLabelledAsksForOneAgent: the check sends the exact label and asks for archived agents
// in one request for one agent, which subscribes to nothing.
func TestHasAgentLabelledAsksForOneAgent(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	with := func(a map[string]any, labels map[string]any) map[string]any { a["labels"] = labels; return a }
	f.SetAgents(
		with(paseotest.Agent("a1", "w1", "idle"), map[string]any{"team": "red-2"}),
		with(paseotest.Agent("a2", "w1", "idle"), map[string]any{"other": "red"}),
		with(paseotest.Agent("a3", "w1", "idle"), map[string]any{"team": "blue"}),
		with(archivedAgent("a4"), map[string]any{"team": "green", "other": "x"}),
		with(archivedAgent("a5"), map[string]any{"team": "green"}),
	)
	c := dial(t, f)
	for value, want := range map[string]bool{"blue": true, "green": true, "red": false, "red-2": true, "gree": false, "Green": false, "": false} {
		got, err := c.HasAgentLabelled(ctx5(t), "team", value)
		if err != nil || got != want {
			t.Errorf("HasAgentLabelled(%q) = %v, %v, want %v", value, got, err, want)
		}
	}
	reqs := f.Requests("fetch_agents_request")
	if len(reqs) != 7 {
		t.Fatalf("%d requests for 7 checks", len(reqs))
	}
	for _, r := range reqs {
		filter, _ := r["filter"].(map[string]any)
		labels, _ := filter["labels"].(map[string]any)
		page, _ := r["page"].(map[string]any)
		if _, ok := labels["team"].(string); !ok || len(labels) != 1 || len(filter) != 2 || filter["includeArchived"] != true || page["limit"] != 1.0 {
			t.Errorf("request = %v", r)
		}
		if _, ok := r["subscribe"]; ok {
			t.Errorf("the check subscribes to agent updates")
		}
	}
}

// TestHasAgentLabelledSaysWhenTheFilterWasIgnored: a daemon that lists other agents has not said
// that the one asked for is missing.
func TestHasAgentLabelledSaysWhenTheFilterWasIgnored(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "idle"))
	f.IgnoreLabelFilter()
	if has, err := dial(t, f).HasAgentLabelled(ctx5(t), "team", "red"); has || !errors.Is(err, ErrLabelFilterIgnored) {
		t.Fatalf("HasAgentLabelled = %v, %v, want ErrLabelFilterIgnored", has, err)
	}
}

// TestAgentsWithArchivedLeavesTheSubscriptionAlone: an inclusive read on a connection that
// already watches agents opens no second subscription, and the watcher still gets an archived
// agent as a removal.
func TestAgentsWithArchivedLeavesTheSubscriptionAlone(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetAgents(paseotest.Agent("a1", "w1", "idle"), paseotest.Agent("a2", "w1", "idle"))
	c := dial(t, f)
	ctx := ctx5(t)
	if _, err := c.Agents(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AgentsWithArchived(ctx); err != nil {
		t.Fatal(err)
	}
	subscribed := 0
	for _, r := range f.Requests("fetch_agents_request") {
		if _, ok := r["subscribe"]; ok {
			subscribed++
		}
	}
	if subscribed != 1 {
		t.Errorf("%d agent subscriptions, want the ordinary one alone", subscribed)
	}
	if err := c.ArchiveAgent(ctx, "a2"); err != nil {
		t.Fatal(err)
	}
	if e := nextEvent(t, c); e.AgentRemoved != "a2" {
		t.Errorf("update = %s, want a2's removal", describe(e))
	}
}

func TestAgentFieldsAreReadAndPrivateOnesAreNot(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetAgents(paseotest.Agent("a1", "w1", "running"))
	c := dial(t, f)
	agents, err := c.Agents(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0]
	if a.ID != "a1" || a.Title != "Agent a1" || a.Provider != "claude" || a.ModelName() != "claude-opus-5-5" ||
		a.Thinking() != "medium" || a.Status != "running" || a.WorkspaceID != "w1" || a.Cwd != "/w/w1" ||
		a.CreatedAt.IsZero() || a.UpdatedAt.IsZero() || a.LastUserMessageAt.IsZero() || a.ParentAgentID() != "parent-1" {
		t.Errorf("agent = %+v", a)
	}
	if strings.Contains(fmt.Sprintf("%+v", a), "never copied") {
		t.Errorf("agent kept its persistence metadata, which can hold credentials")
	}
}

func TestWorkspacesReadEveryPage(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	var descs []map[string]any
	for i := range 250 {
		descs = append(descs, paseotest.Workspace(fmt.Sprintf("w%03d", i), "worktree", "running"))
	}
	f.SetWorkspaces(descs...)
	c := dial(t, f)
	ws, err := c.Workspaces(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 250 {
		t.Fatalf("got %d", len(ws))
	}
	w := ws[0]
	if w.ID != "w000" || w.Name != "ws w000" || w.Kind != "worktree" || w.Status != "running" || w.Directory != "/w/w000" ||
		w.Project != "example/app" || w.Branch() != "feature/x" || !w.Dirty() || w.Additions() != 12 || w.Deletions() != 3 ||
		w.CreatedAt.IsZero() || !w.ActivityAt.IsZero() {
		t.Errorf("workspace = %+v", w)
	}
	if _, ok := f.Requests("fetch_workspaces_request")[0]["subscribe"]; !ok {
		t.Errorf("workspaces are not subscribed to")
	}
}

func TestPushedUpdatesArriveAsEvents(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if _, err := c.Agents(ctx5(t)); err != nil {
		t.Fatal(err)
	}
	f.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a9", "w1", "running")})
	f.Push("agent_update", map[string]any{"kind": "remove", "agentId": "a8"})
	f.Push("workspace_update", map[string]any{"kind": "upsert", "workspace": paseotest.Workspace("w9", "local_checkout", "done")})
	f.Push("workspace_update", map[string]any{"kind": "remove", "id": "w8"})
	f.Push("agent_stream", map[string]any{"agentId": "a9"}) // not an update: ignored
	var got []string
	for len(got) < 4 {
		select {
		case e := <-c.Events():
			switch {
			case e.Agent != nil:
				got = append(got, "agent+"+e.Agent.ID)
			case e.AgentRemoved != "":
				got = append(got, "agent-"+e.AgentRemoved)
			case e.Workspace != nil:
				got = append(got, "ws+"+e.Workspace.ID)
			case e.WorkspaceRemoved != "":
				got = append(got, "ws-"+e.WorkspaceRemoved)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("events so far %v", got)
		}
	}
	if strings.Join(got, " ") != "agent+a9 agent-a8 ws+w9 ws-w8" {
		t.Errorf("events = %v", got)
	}
}

func describe(e Event) string {
	switch {
	case e.Agent != nil:
		return "agent+" + e.Agent.ID + ":" + e.Agent.Title
	case e.AgentRemoved != "":
		return "agent-" + e.AgentRemoved
	case e.Workspace != nil:
		return "ws+" + e.Workspace.ID
	case e.WorkspaceRemoved != "":
		return "ws-" + e.WorkspaceRemoved
	}
	return "?"
}

func nextEvent(t *testing.T, c *Client) Event {
	t.Helper()
	select {
	case e := <-c.Events():
		return e
	case <-c.Done():
		t.Fatalf("connection ended while updates were waiting: %v", c.Err())
	case <-time.After(3 * time.Second):
		t.Fatal("no update arrived")
	}
	return Event{}
}

// TestUpdatesWaitForAReaderThatHasNotRunYet: a burst the daemon pushed faster than the reader of
// Events was scheduled is no sign of a stuck reader. The connection stays, replies to requests
// still arrive while the updates wait, and the reader then gets every agent's latest state.
func TestUpdatesWaitForAReaderThatHasNotRunYet(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if _, err := c.Agents(ctx5(t)); err != nil {
		t.Fatal(err)
	}
	const burst = 900
	for i := range burst {
		a := paseotest.Agent("a2", "w1", "running")
		a["title"] = fmt.Sprintf("burst %d", i)
		f.Push("agent_update", map[string]any{"kind": "upsert", "agent": a})
	}
	f.Push("agent_update", map[string]any{"kind": "remove", "agentId": "a3"})
	// the reply comes after every update on the connection, so the client has read them all
	if _, err := c.DaemonStatus(ctx5(t)); err != nil {
		t.Fatalf("a request while updates wait: %v", err)
	}
	if err := c.Err(); err != nil {
		t.Fatalf("connection ended: %v", err)
	}
	last := -1
	for {
		e := nextEvent(t, c)
		if e.AgentRemoved == "a3" {
			break
		}
		var i int
		if e.Agent == nil || e.Agent.ID != "a2" {
			t.Fatalf("unexpected update %s", describe(e))
		}
		if _, err := fmt.Sscanf(e.Agent.Title, "burst %d", &i); err != nil || i <= last {
			t.Fatalf("update %q after burst %d", e.Agent.Title, last)
		}
		last = i
	}
	if last != burst-1 {
		t.Errorf("the last update before the removal was burst %d, want %d", last, burst-1)
	}
}

// TestWaitingUpdatesKeepEachOnesLatestInOrder: while updates wait for the reader, a newer one for
// the same agent or workspace replaces the waiting one and goes to the back, so the reader sees
// each one's latest state (a removal included) in the order the daemon sent them.
func TestWaitingUpdatesKeepEachOnesLatestInOrder(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if _, err := c.Agents(ctx5(t)); err != nil {
		t.Fatal(err)
	}
	// the first update waiting may already be on its way to the reader: make it one nothing replaces
	f.Push("workspace_update", map[string]any{"kind": "upsert", "workspace": paseotest.Workspace("w0", "directory", "done")})
	if _, err := c.DaemonStatus(ctx5(t)); err != nil {
		t.Fatal(err)
	}
	f.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a2", "w1", "running")})
	f.Push("workspace_update", map[string]any{"kind": "upsert", "workspace": paseotest.Workspace("w1", "worktree", "running")})
	f.Push("agent_update", map[string]any{"kind": "remove", "agentId": "a2"})
	f.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a3", "w1", "idle")})
	f.Push("workspace_update", map[string]any{"kind": "remove", "id": "w1"})
	if _, err := c.DaemonStatus(ctx5(t)); err != nil {
		t.Fatal(err)
	}
	var got []string
	for len(got) == 0 || got[len(got)-1] != "ws-w1" {
		got = append(got, describe(nextEvent(t, c)))
	}
	if s := strings.Join(got, " "); s != "ws+w0 agent-a2 agent+a3:Agent a3 ws-w1" {
		t.Errorf("updates = %s", s)
	}
}

// TestAReaderThatStopsTakingUpdatesLosesTheConnection: a reader that leaves an update untaken for
// the stall limit, or lets more agents and workspaces wait than the limit, is stuck: the
// connection ends and says why, so the caller reconnects and reads everything again.
// Not parallel: it changes the limits for the clients it dials.
func TestAReaderThatStopsTakingUpdatesLosesTheConnection(t *testing.T) {
	restore := SetUpdateLimitsForTest(200*time.Millisecond, 8)
	defer restore()
	f := paseotest.New(t, token)

	stalled := dial(t, f)
	f.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent("a2", "w1", "running")})
	select {
	case <-stalled.Done():
		if err := stalled.Err(); err == nil || !strings.Contains(err.Error(), "took no update") {
			t.Errorf("Err() = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a reader that took no update kept the connection")
	}

	f.DropAll()
	full := dial(t, f)
	for i := range 10 {
		f.Push("agent_update", map[string]any{"kind": "upsert", "agent": paseotest.Agent(fmt.Sprintf("a%d", i), "w1", "running")})
	}
	select {
	case <-full.Done():
		if err := full.Err(); err == nil || !strings.Contains(err.Error(), "waiting") {
			t.Errorf("Err() = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("more agents waiting than the limit kept the connection")
	}
}

func TestADroppedConnectionEndsTheClient(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	f.DropAll()
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("client did not notice the dropped connection")
	}
	if c.Err() == nil {
		t.Errorf("Err() is nil after the connection dropped")
	}
	if _, err := c.DaemonStatus(ctx5(t)); err == nil {
		t.Errorf("a request on a dropped connection should fail at once")
	}
}

func TestLocalTargetReadsThePaseoHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(home, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("paseo.pid", `{"pid": 1, "listen": "0.0.0.0:6767", "hostname": "host-1"}`, 0o644)
	write("local-credential", token+"\n", 0o600)
	tgt, err := LocalTarget(home, "intelligence-host")
	if err != nil {
		t.Fatal(err)
	}
	if tgt.URL != "ws://127.0.0.1:6767/ws" || tgt.Token != token || tgt.ClientID != "intelligence-host" {
		t.Errorf("target = %+v (an all-interfaces listen is dialed on loopback)", tgt)
	}
	write("paseo.pid", `{"pid": 1, "listen": "192.0.2.9:7000"}`, 0o644)
	if tgt, _ := LocalTarget(home, "x"); tgt.URL != "ws://192.0.2.9:7000/ws" {
		t.Errorf("url = %q", tgt.URL)
	}
	write("paseo.pid", `{"pid": 1, "listen": "/run/paseo.sock"}`, 0o644)
	if _, err := LocalTarget(home, "x"); err == nil {
		t.Errorf("a unix socket listen is not supported yet and should say so")
	}
}

func TestLocalTargetExplainsAMissingDaemon(t *testing.T) {
	t.Parallel()
	if _, err := LocalTarget(t.TempDir(), "x"); err == nil || !strings.Contains(err.Error(), "paseo.pid") {
		t.Fatalf("err = %v", err)
	}
}

func TestTimelineReadsWholeThenAfterACursor(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetTimeline("a1", "ep1",
		paseotest.Entry(1, 1, paseotest.Message("user_message", "fix the login")),
		paseotest.Entry(2, 5, paseotest.Message("assistant_message", "on it")),
		paseotest.Entry(6, 6, paseotest.ToolCall("Bash", "completed")))
	c := dial(t, f)
	tl, err := c.Timeline(ctx5(t), "a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tl.Epoch != "ep1" || tl.Reset || len(tl.Entries) != 3 {
		t.Fatalf("timeline = %+v", tl)
	}
	e := tl.Entries[1]
	if e.SeqStart != 2 || e.SeqEnd != 5 || e.TurnID != "turn-1" || e.Provider != "claude" || e.Timestamp.IsZero() ||
		!strings.Contains(string(e.Item), `"on it"`) {
		t.Errorf("entry = %+v", e)
	}
	req := f.Requests("fetch_agent_timeline_request")[0]
	if req["direction"] != "tail" || req["limit"] != float64(0) {
		t.Errorf("first read = %v, want the whole tail (limit 0 is everything)", req)
	}

	tl, err = c.Timeline(ctx5(t), "a1", &Cursor{Epoch: "ep1", Seq: 5})
	if err != nil {
		t.Fatal(err)
	}
	if tl.Reset || len(tl.Entries) != 1 || tl.Entries[0].SeqStart != 6 {
		t.Fatalf("after seq 5 = %+v", tl)
	}
}

func TestTimelineFromAnotherEpochIsAWholeReset(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetTimeline("a1", "ep2", paseotest.Entry(1, 1, paseotest.Message("user_message", "again")))
	c := dial(t, f)
	tl, err := c.Timeline(ctx5(t), "a1", &Cursor{Epoch: "ep1", Seq: 40})
	if err != nil {
		t.Fatal(err)
	}
	if !tl.Reset || tl.Epoch != "ep2" || len(tl.Entries) != 1 {
		t.Fatalf("timeline = %+v, want a reset with the whole new timeline", tl)
	}
}

func TestTimelineErrorsComeBack(t *testing.T) {
	t.Parallel()
	c := dial(t, paseotest.New(t, token))
	if _, err := c.Timeline(ctx5(t), "nope", nil); err == nil || !strings.Contains(err.Error(), "agent not found") {
		t.Fatalf("err = %v", err)
	}
}

// creation writes what the daemon keeps of one workspace creation in home/creations: the receipt,
// named for the creation's identity, and the claim on the workspace id, which names the receipt.
func creation(t *testing.T, home, workspaceID, key string) {
	t.Helper()
	dir := filepath.Join(home, "creations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	identity := "4b1c" + strings.Repeat("0", 60)
	receipt := `{"fingerprint":"f","inFlight":null,"snapshot":{"kind":"workspace","idempotencyKey":"` + key +
		`","phase":"completed","workspaceId":"` + workspaceID + `"}}`
	// sha256 of the JSON ["workspace","<id>"], as the daemon names a workspace's claim
	sum := sha256.Sum256([]byte(`["workspace","` + workspaceID + `"]`))
	for name, body := range map[string]string{identity + ".json": receipt, hex.EncodeToString(sum[:]) + ".claim": identity} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCreationKeyReadsTheDaemonsReceipt(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	creation(t, home, "wks_5d8ec80b0643cc24", "draft_msg_1794182094800_sw78to36g")
	key, err := CreationKey(home, "wks_5d8ec80b0643cc24")
	if err != nil || key != "draft_msg_1794182094800_sw78to36g" {
		t.Errorf("key = %q, %v", key, err)
	}
	// a workspace made before the daemon kept receipts, or opened rather than created, has none
	if key, err := CreationKey(home, "wks_0000000000000000"); err != nil || key != "" {
		t.Errorf("no receipt: key = %q, %v", key, err)
	}
	if key, err := CreationKey(t.TempDir(), "wks_5d8ec80b0643cc24"); err != nil || key != "" {
		t.Errorf("no creations dir: key = %q, %v", key, err)
	}
}

func TestCreatedInTheApp(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]bool{
		"draft_msg_1794182094800_sw78to36g":    true,  // the app's composer
		"0c8e2b1e-5a6f-4c55-9d7e-0d6a3f2b9c11": false, // CLI, MCP
		"intelligence.command=42":              false,
		"":                                     false,
	} {
		if got := CreatedInApp(key); got != want {
			t.Errorf("CreatedInApp(%q) = %v", key, got)
		}
	}
}

func TestProviderCatalog(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	loading := map[string]any{"provider": "codex", "status": "loading", "enabled": true}
	f.SetCatalog(paseotest.CatalogEntry("claude"), loading, map[string]any{"provider": "pi", "status": "error", "error": "boom"})
	c := dial(t, f)
	got, err := c.ProviderCatalog(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("catalog = %+v", got)
	}
	cl := got[0]
	if cl.Provider != "claude" || cl.Status != "ready" || cl.Label != "Claude" || cl.DefaultModeID != "auto" {
		t.Errorf("claude = %+v", cl)
	}
	// a model the daemon marks unselectable is left out, as Paseo's own pickers do
	if len(cl.Models) != 2 || cl.Models[0].ID != "claude-opus-5-5" || !cl.Models[0].IsDefault || cl.Models[0].Label != "Opus 5.5" ||
		cl.Models[0].DefaultThinking != "medium" || len(cl.Models[0].ThinkingOptions) != 3 || cl.Models[0].ThinkingOptions[1].ID != "medium" ||
		cl.Models[1].ID != "claude-sonnet-5-5" {
		t.Errorf("claude models = %+v", cl.Models)
	}
	if len(cl.Modes) != 2 || cl.Modes[1].ID != "bypassPermissions" || cl.Modes[1].Label != "Bypass" {
		t.Errorf("claude modes = %+v", cl.Modes)
	}
	if got[1].Status != "loading" || got[2].Status != "error" || got[2].Error != "boom" {
		t.Errorf("others = %+v", got[1:])
	}
	if r := f.Requests("get_providers_snapshot_request"); len(r) != 1 {
		t.Errorf("requests = %v", r)
	}
}

// TestARequestWhoseContextEndedLeavesTheConnectionUp: the connection is shared by every reader on
// the host, so one caller's spent context (a sync pass past its deadline, a command given up on)
// fails that caller's request and nothing else. The websocket library closes the whole connection
// when a write's context ends while it holds the write lock, which dropped a busy host's connection
// hundreds of times a day.
func TestARequestWhoseContextEndedLeavesTheConnectionUp(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	spent, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithTimeout(context.Background(), -time.Second)
	defer cancel2()
	for i := 0; i < 200; i++ {
		ctx := spent
		if i%2 == 1 {
			ctx = expired
		}
		if _, err := c.DaemonStatus(ctx); err == nil {
			t.Fatalf("request %d with an ended context succeeded", i)
		}
	}
	select {
	case <-c.Done():
		t.Fatalf("connection closed by a caller's ended context: %v", c.Err())
	default:
	}
	if _, err := c.DaemonStatus(ctx5(t)); err != nil {
		t.Fatalf("next request: %v", err)
	}
	if n := f.Connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// TestRequestsGivenUpOnWhileTheDaemonIsSlowLeaveTheConnectionUp: a daemon too busy to answer in
// time makes its callers give up, one by one, without dropping the connection the others share.
func TestRequestsGivenUpOnWhileTheDaemonIsSlowLeaveTheConnectionUp(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	f.Silence()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%8)*time.Millisecond)
			defer cancel()
			_, _ = c.CheckoutDiff(ctx, "/work/x")
		}()
	}
	wg.Wait()
	select {
	case <-c.Done():
		t.Fatalf("connection closed by callers giving up: %v", c.Err())
	default:
	}
}

func TestAddProjectAndRefreshProviderCatalog(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	var refreshed []string
	f.OnRefreshCatalog(func(provs []string) { refreshed = append(refreshed, provs...) })
	c := dial(t, f)

	p, err := c.AddProject(ctx5(t), "/home/someone/dev/org/app")
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	if p.Directory != "/home/someone/dev/org/app" || p.Name != "app" || p.Kind != "git" || p.ID == "" {
		t.Fatalf("project = %+v", p)
	}
	list, err := c.Projects(ctx5(t))
	if err != nil || len(list) != 1 || list[0].Directory != "/home/someone/dev/org/app" {
		t.Fatalf("Projects = %+v, %v", list, err)
	}
	if err := c.RefreshProviderCatalog(ctx5(t), []string{"claude", "antigravity"}); err != nil {
		t.Fatalf("RefreshProviderCatalog: %v", err)
	}
	if strings.Join(refreshed, ",") != "claude,antigravity" {
		t.Fatalf("refreshed = %v", refreshed)
	}
}

func TestNativeSessionID(t *testing.T) {
	t.Parallel()
	const (
		u1 = "11111111-1111-4111-8111-111111111111"
		u2 = "22222222-2222-4222-8222-222222222222"
	)
	plugin := func(body string) string { return "plugin:" + body }
	cases := []struct {
		name     string
		provider string
		raw      string
		want     string
	}{
		{"claude bare uuid", "claude", u1, u1},
		{"claude upper uuid", "claude", strings.ToUpper(u1), u1},
		{"claude rejects plugin wrapper", "claude", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"claude rejects non-uuid", "claude", "not-a-uuid", ""},
		{"codex bare uuid", "codex", u2, u2},
		{"codex rejects plugin wrapper", "codex", plugin(`{"version":1,"data":{"sessionId":"` + u2 + `"}}`), ""},
		{"antigravity plugin v1", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}}`), u1},
		{"antigravity plugin v1 upper", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + strings.ToUpper(u1) + `"}}`), u1},
		{"gemini plugin v1", "gemini", plugin(`{"version":1,"data":{"sessionId":"` + u2 + `"}}`), u2},
		{"antigravity bare uuid", "antigravity", u1, u1},
		{"antigravity rejects wrong version", "antigravity", plugin(`{"version":2,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects missing version", "antigravity", plugin(`{"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects extra top field", "antigravity", plugin(`{"version":1,"extra":true,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects extra data field", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `","secret":"x"}}`), ""},
		{"antigravity rejects trailing tokens", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}}{}`), ""},
		{"antigravity rejects non-uuid plugin session", "antigravity", plugin(`{"version":1,"data":{"sessionId":"conv-123"}}`), ""},
		{"antigravity rejects malformed plugin json", "antigravity", plugin(`{bad`), ""},
		{"antigravity rejects oversized plugin", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}}` + strings.Repeat(" ", 4096)), ""},
		// Ambiguous plugin handles: duplicate keys, mixed-case duplicates, escaped field aliases,
		// non-canonical whitespace inside or around UUIDs, and trailing input.
		{"antigravity rejects duplicate version 2 then 1", "antigravity", plugin(`{"version":2,"version":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects duplicate version 1 then 1", "antigravity", plugin(`{"version":1,"version":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects duplicate data", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u2 + `"},"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects duplicate sessionId", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u2 + `","sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects mixed-case version key", "antigravity", plugin(`{"Version":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects mixed-case duplicate version", "antigravity", plugin(`{"Version":2,"version":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects mixed-case data key", "antigravity", plugin(`{"version":1,"Data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects mixed-case duplicate data", "antigravity", plugin(`{"version":1,"Data":{"sessionId":"` + u2 + `"},"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects mixed-case sessionId key", "antigravity", plugin(`{"version":1,"data":{"sessionid":"` + u1 + `"}}`), ""},
		{"antigravity rejects mixed-case duplicate sessionId", "antigravity", plugin(`{"version":1,"data":{"sessionid":"` + u2 + `","sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects escaped version key", "antigravity", plugin(`{"vers\u0069on":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects escaped data key", "antigravity", plugin(`{"version":1,"d\u0061ta":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects escaped sessionId key", "antigravity", plugin(`{"version":1,"data":{"session\u0049d":"` + u1 + `"}}`), ""},
		{"antigravity rejects escaped uuid value", "antigravity", plugin(`{"version":1,"data":{"sessionId":"\u00311111111-1111-4111-8111-111111111111"}}`), ""},
		{"antigravity rejects leading space in plugin uuid", "antigravity", plugin(`{"version":1,"data":{"sessionId":" ` + u1 + `"}}`), ""},
		{"antigravity rejects trailing space in plugin uuid", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + ` "}}`), ""},
		{"antigravity rejects interior space in plugin uuid", "antigravity", plugin(`{"version":1,"data":{"sessionId":"11111111- 1111-4111-8111-111111111111"}}`), ""},
		{"antigravity rejects newline in plugin uuid", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `\n"}}`), ""},
		{"antigravity rejects float version", "antigravity", plugin(`{"version":1.0,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"antigravity rejects trailing text", "antigravity", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}} trailing`), ""},
		{"antigravity accepts reordered canonical keys", "antigravity", plugin(`{"data":{"sessionId":"` + u1 + `"},"version":1}`), u1},
		{"claude rejects whitespace around bare uuid", "claude", " " + u1 + " ", ""},
		{"unknown provider rejects uuid", "opencode", u1, ""},
		{"unknown provider rejects plugin", "opencode", plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}}`), ""},
		{"empty provider rejects uuid", "", u1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NativeSessionID(c.provider, c.raw); got != c.want {
				t.Errorf("NativeSessionID(%q, %q) = %q, want %q", c.provider, c.raw, got, c.want)
			}
		})
	}

	// Agent.NativeSessionID decodes antigravity plugin persistence without reading metadata.
	f := paseotest.New(t, token)
	agy := paseotest.Agent("agy-1", "w1", "idle")
	agy["provider"] = "antigravity"
	agy["persistence"] = map[string]any{
		"sessionId": plugin(`{"version":1,"data":{"sessionId":"` + u1 + `"}}`),
		"metadata":  map[string]any{"secret": "never copied"},
	}
	f.SetAgents(agy)
	c := dial(t, f)
	agents, err := c.AgentsWithArchived(ctx5(t))
	if err != nil || len(agents) != 1 {
		t.Fatalf("AgentsWithArchived = %+v, %v", agents, err)
	}
	if got := agents[0].NativeSessionID(); got != u1 {
		t.Errorf("Agent.NativeSessionID() = %q, want %q", got, u1)
	}
	if strings.Contains(fmt.Sprintf("%+v", agents[0]), "never copied") {
		t.Errorf("agent decoded persistence metadata")
	}
}
