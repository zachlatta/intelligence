// Package paseotest is a fake Paseo daemon that speaks the protocol's daemon side, for tests.
package paseotest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Daemon speaks the Paseo daemon's side of the protocol: hello, the three reads, paging,
// subscriptions and pushed updates. Everything it was sent is recorded. An agent listing honours
// its page's archived filter, as the daemon does (listedAgents).
type Daemon struct {
	onCancel func(agent string) bool
	t        *testing.T
	token    string
	srv      *httptest.Server

	mu                 sync.Mutex
	hellos             []map[string]any
	requests           []map[string]any
	conns              []*websocket.Conn
	agents             []map[string]any
	archivedAgents     map[string]map[string]any
	archivedWorkspaces map[string]map[string]any
	missingWorktrees   map[string]bool
	gitWorktrees       bool // GitWorktrees
	rpcErrors          map[string]string
	unrecoverable      map[string]string
	workspaces         []map[string]any
	projects           []map[string]any
	projectsErr        string                   // project.list answers rpc_error with this
	statusErr          string                   // daemon.get_status answers rpc_error with this
	silent             bool                     // never answers requests
	delays             map[string]time.Duration // how long to wait before answering each request type, as a busy daemon does
	accepted           int
	tcpOwnerless       bool // the TCP listener refuses the local credential, as Paseo 0.22's does
	timelines          map[string]timeline
	created            map[string]map[string]any // what each creation idempotency key made
	createdRequest     map[string]string         // each creation key's request, to refuse a different one
	refuseCreateAgent  func(msg map[string]any) string
	importAgent        importAnswer         // OnImport
	loseCreateReply    *string              // LoseCreateReply
	ignoreLabelFilter  bool                 // IgnoreLabelFilter
	onAgentPage        func(map[string]any) // OnAgentPage
	moves              int                  // MoveAgent calls
	live               bool                 // Live
	starting           map[string]bool      // live agents that have not begun
	nextID             int

	schedules   []map[string]any  // schedules.go
	noSchedules bool              // every schedule request fails, as on a daemon without them
	runOnce     map[string]waiter // run-once requests waiting for their run to end, by run id

	catalog          []map[string]any // catalog.go
	catalogSet       bool
	statusProviders  []any // catalog.go: the providers the status lists, once set
	onRefreshCatalog func(providers []string)

	diffs map[string]diff // diff.go, by checkout directory

	// timeline subscriptions (agent.timeline.set_subscription), by subscription id: the
	// connection and the agents whose agent_stream events it gets
	timelineSubs map[string]timelineSub
}

type importAnswer = func(msg map[string]any) (agent map[string]any, timeline []map[string]any, refusal string)

type timelineSub struct {
	conn   *websocket.Conn
	agents map[string]bool
}

// RefuseCreateAgent makes agent.create.request return the non-empty error string fn returns,
// still reserving the request's idempotency key as Paseo does. Passing nil clears it.
func (f *Daemon) RefuseCreateAgent(fn func(msg map[string]any) string) {
	f.mu.Lock()
	f.refuseCreateAgent = fn
	f.mu.Unlock()
}

// OnImport answers import_agent_request with what fn makes of it: changes to the imported agent's snapshot, the
// timeline it has from its session, and a refusal ("" for none). Without fn an import is an agent with no history, as
// Claude's of a session it does not have is.
func (f *Daemon) OnImport(fn importAnswer) {
	f.mu.Lock()
	f.importAgent = fn
	f.mu.Unlock()
}

// LoseCreateReply makes agent.create.request make its agent and then not say so: it answers with
// refusal, or not at all when refusal is "". A nil refusal answers normally again.
func (f *Daemon) LoseCreateReply(refusal *string) {
	f.mu.Lock()
	f.loseCreateReply = refusal
	f.mu.Unlock()
}

// IgnoreLabelFilter makes fetch_agents_request list agents as if its filter named no labels: what
// a daemon does with a filter field it does not know (its schema drops the field and says nothing).
func (f *Daemon) IgnoreLabelFilter() { f.mu.Lock(); f.ignoreLabelFilter = true; f.mu.Unlock() }

// OnAgentPage lets fn change each fetch_agents_response's payload (entries, pageInfo) before it is
// sent. fn must not call the Daemon.
func (f *Daemon) OnAgentPage(fn func(payload map[string]any)) {
	f.mu.Lock()
	f.onAgentPage = fn
	f.mu.Unlock()
}

// GitWorktrees makes workspace.create.request make its git worktree for real, as Paseo does: the
// new branch from the base asked for, in <repository>-worktrees/<branch>. A git failure is its answer.
func (f *Daemon) GitWorktrees() { f.mu.Lock(); f.gitWorktrees = true; f.mu.Unlock() }

func addWorktree(cwd, dir, branch, base string) error {
	args := []string{"-C", cwd, "worktree", "add", "--no-track", "-b", branch, dir}
	if base != "" {
		args = append(args, base)
	}
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add: %w: %s", err, out)
	}
	return nil
}

// FailProjects makes project.list answer rpc_error with msg ("" answers normally).
func (f *Daemon) FailProjects(msg string) { f.mu.Lock(); f.projectsErr = msg; f.mu.Unlock() }

// FailRequest injects a daemon RPC refusal for a specific protocol operation.
func (f *Daemon) FailRequest(kind, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rpcErrors == nil {
		f.rpcErrors = map[string]string{}
	}
	f.rpcErrors[kind] = message
}

func (f *Daemon) UnrecoverableWorkspace(id, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unrecoverable == nil {
		f.unrecoverable = map[string]string{}
	}
	f.unrecoverable[id] = reason
}

func (f *Daemon) SetProjects(projects ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.projects = projects
}

// OnRefreshCatalog registers a callback fired on refresh_providers_snapshot_request.
func (f *Daemon) OnRefreshCatalog(fn func(providers []string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onRefreshCatalog = fn
}

type timeline struct {
	epoch   string
	entries []map[string]any
}

// SetTimeline sets agent's projected timeline: its epoch and entries (see Entry), in seq order.
func (f *Daemon) SetTimeline(agent, epoch string, entries ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.timelines == nil {
		f.timelines = map[string]timeline{}
	}
	f.timelines[agent] = timeline{epoch, entries}
}

// Entry is a timeline entry covering seqs start..end, holding item (such as Message or ToolCall).
func Entry(start, end int, item map[string]any) map[string]any {
	return map[string]any{"provider": "claude", "item": item, "turnId": "turn-1", "timestamp": "2026-11-08T10:00:00.000Z",
		"seqStart": start, "seqEnd": end, "sourceSeqRanges": []any{}, "collapsed": []any{}}
}

func Message(kind, text string) map[string]any { return map[string]any{"type": kind, "text": text} }

func ToolCall(name, status string) map[string]any {
	return map[string]any{"type": "tool_call", "callId": "call-" + name, "name": name, "status": status,
		"detail": map[string]any{"input": map[string]any{"command": "ls"}}, "error": nil}
}

// SetAgents sets the agent snapshots fetch_agents serves (see Agent).
func (f *Daemon) SetAgents(a ...map[string]any) { f.mu.Lock(); f.agents = a; f.mu.Unlock() }

// SetWorkspaces sets the workspace descriptors fetch_workspaces serves (see Workspace).
func (f *Daemon) SetWorkspaces(w ...map[string]any) { f.mu.Lock(); f.workspaces = w; f.mu.Unlock() }

// OnCancel is called with each agent asked to stop its turn, before it stops; false refuses, and
// the turn goes on. It may call SetAgents, AddAgent or MoveAgent.
func (f *Daemon) OnCancel(fn func(agent string) bool) { f.mu.Lock(); f.onCancel = fn; f.mu.Unlock() }

// WriteTo is someone typing to an agent in Paseo itself at at: its turn runs.
func (f *Daemon) WriteTo(id string, at time.Time) {
	f.mu.Lock()
	if i := f.find(f.agents, id); i >= 0 {
		f.agents[i]["lastUserMessageAt"] = at.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
	}
	f.mu.Unlock()
	f.MoveAgent(id, "running")
}

// AddAgent adds one agent snapshot to those fetch_agents serves.
func (f *Daemon) AddAgent(a map[string]any) {
	f.mu.Lock()
	f.agents = append(f.agents, a)
	f.mu.Unlock()
}

// Agents is a copy of the agent snapshots the daemon has, without those archived with
// archive_agent_request.
func (f *Daemon) Agents() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, 0, len(f.agents))
	for _, a := range f.agents {
		out = append(out, maps.Clone(a))
	}
	return out
}

// AgentStatus is an agent's status as the daemon has it ("" for none).
func (f *Daemon) AgentStatus(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.find(f.agents, id); i >= 0 {
		s, _ := f.agents[i]["status"].(string)
		return s
	}
	return ""
}

// MoveAgent gives agent id a status and a newer updatedAt and tells every connection, as the daemon
// does when an agent works or stops.
func (f *Daemon) MoveAgent(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveLocked(id, status)
}

func (f *Daemon) moveLocked(id, status string) {
	f.beginLocked(id)
	i := f.find(f.agents, id)
	if i < 0 {
		return
	}
	f.moves++
	f.agents[i]["status"] = status
	f.agents[i]["updatedAt"] = time.Date(2026, 11, 8, 11, 0, f.moves, 0, time.UTC).Format(time.RFC3339)
	if f.live {
		f.agents[i]["updatedAt"] = f.now()
	}
	f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": f.agents[i]})
}

// FailStatus makes daemon.get_status answer rpc_error with msg ("" answers normally).
func (f *Daemon) FailStatus(msg string) { f.mu.Lock(); f.statusErr = msg; f.mu.Unlock() }

// Silence makes the daemon read requests and never answer them.
func (f *Daemon) Silence() { f.mu.Lock(); f.silent = true; f.mu.Unlock() }

// Delay makes the daemon wait d before answering each request of type kind, holding up the
// requests after it on the same connection as a busy daemon does. Pushes still go out.
func (f *Daemon) Delay(kind string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.delays == nil {
		f.delays = map[string]time.Duration{}
	}
	f.delays[kind] = d
}

func (f *Daemon) Hellos() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.hellos...)
}

func (f *Daemon) Connections() int { f.mu.Lock(); defer f.mu.Unlock(); return f.accepted }

// LocalHost reports whether a request's Host header is one Paseo's default allowlist takes:
// localhost, 127.0.0.1 or ::1, with any port. Anything else (a Unix-socket dial's made-up host
// too) gets 403 from a real daemon.
func LocalHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func New(t *testing.T, token string) *Daemon {
	t.Helper()
	f := &Daemon{t: t, token: token}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *Daemon) URL() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws" }

// ownerConn marks a request that came in on the owner socket.
type ownerConn struct{}

// ServeOwnerSocket also serves the daemon on a Unix socket at path, as Paseo 0.22 and later serve
// their owner: a connection there is the owner's, so its hello needs no credential.
func (f *Daemon) ServeOwnerSocket(path string) {
	f.t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		f.t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(w, r.WithContext(context.WithValue(r.Context(), ownerConn{}, true)))
	})}
	go func() { _ = srv.Serve(l) }()
	f.t.Cleanup(func() { _ = srv.Close() })
}

// RefuseLocalCredential makes the TCP listener refuse a hello with the local credential, as Paseo
// 0.22 and later do: only the owner socket admits the owner without a password.
func (f *Daemon) RefuseLocalCredential() { f.mu.Lock(); f.tcpOwnerless = true; f.mu.Unlock() }

func (f *Daemon) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ws" {
		http.NotFound(w, r)
		return
	}
	if !LocalHost(r.Host) {
		// Paseo's DNS-rebinding guard: a Host that is not loopback is refused before the upgrade.
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(1 << 20)
	ctx := r.Context()
	owner, _ := ctx.Value(ownerConn{}).(bool)
	f.mu.Lock()
	f.conns = append(f.conns, c)
	f.accepted++
	ownerless := f.tcpOwnerless
	f.mu.Unlock()
	helloed := false
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			c.Close(4000, "bad json")
			return
		}
		if m["type"] == "hello" {
			f.mu.Lock()
			f.hellos = append(f.hellos, m)
			f.mu.Unlock()
			auth, _ := m["auth"].(map[string]any)
			if !owner && (ownerless || auth["kind"] != "localCredential" || auth["token"] != f.token) {
				f.write(c, map[string]any{"type": "hello.rejected", "reason": "incorrect_password"})
				c.Close(4001, "Incorrect password")
				return
			}
			helloed = true
			f.write(c, session("status", map[string]any{"status": "server_info", "serverId": "srv_test", "hostname": "host-1",
				"version": "0.15.3", "protocolVersion": 1}))
			continue
		}
		if !helloed {
			c.Close(4002, "Session message before hello")
			return
		}
		msg, _ := m["message"].(map[string]any)
		f.mu.Lock()
		f.requests = append(f.requests, msg)
		silent := f.silent
		kind, _ := msg["type"].(string)
		delay := f.delays[kind]
		f.mu.Unlock()
		if silent {
			continue
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
		f.answer(c, msg)
	}
}

func (f *Daemon) answer(c *websocket.Conn, msg map[string]any) {
	id, _ := msg["requestId"].(string)
	f.mu.Lock()
	defer f.mu.Unlock()
	str := func(k string) string { s, _ := msg[k].(string); return s }
	if reason := f.rpcErrors[str("type")]; reason != "" {
		f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": reason}))
		return
	}
	if !validFetch(msg) {
		// the daemon validates every request against its schema and answers a bad one this way
		f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "Unknown request, try upgrading the daemon"}))
		return
	}
	switch msg["type"] {
	case "agent.timeline.set_subscription.request":
		f.nextID++
		sub := fmt.Sprintf("sub-%d", f.nextID)
		ids, _ := msg["agentIds"].([]any)
		set := map[string]bool{}
		var list []any
		for _, x := range ids {
			if s, ok := x.(string); ok && !set[s] {
				set[s] = true
				list = append(list, s)
			}
		}
		if f.timelineSubs == nil {
			f.timelineSubs = map[string]timelineSub{}
		}
		f.timelineSubs[sub] = timelineSub{conn: c, agents: set}
		f.write(c, session("agent.timeline.set_subscription.response", map[string]any{"requestId": id, "agentIds": list, "subscriptionId": sub}))
	case "subscription.release.request":
		delete(f.timelineSubs, str("subscriptionId"))
		f.write(c, session("subscription.release.response", map[string]any{"requestId": id, "subscriptionId": str("subscriptionId")}))
	case "workspace.recovery.inspect.request":
		ws := str("workspaceId")
		state := map[string]any{"kind": "unavailable", "reason": "workspace_not_found", "message": "Workspace not found"}
		if reason := f.unrecoverable[ws]; reason != "" {
			state["reason"] = reason
			state["message"] = "Source repository cannot be recovered"
		} else if f.find(f.workspaces, ws) >= 0 {
			state["reason"] = "workspace_not_archived"
		} else if f.archivedWorkspaces[ws] != nil {
			action := "unarchive"
			if f.missingWorktrees[ws] {
				action = "restore"
			}
			state = map[string]any{"kind": "recoverable", "action": action, "workspaceId": ws}
		}
		f.write(c, session("workspace.recovery.inspect.response", map[string]any{"requestId": id, "state": state}))
	case "workspace.recovery.restore.request":
		ws := str("workspaceId")
		workspace := f.archivedWorkspaces[ws]
		if workspace == nil {
			f.write(c, session("workspace.recovery.restore.response", map[string]any{"requestId": id, "accepted": false, "error": "Workspace cannot be restored"}))
			return
		}
		f.missingWorktrees[ws] = false
		f.workspaces = append(f.workspaces, workspace)
		delete(f.archivedWorkspaces, ws)
		f.pushLocked("workspace_update", map[string]any{"kind": "upsert", "workspace": workspace})
		f.write(c, session("workspace.recovery.restore.response", map[string]any{"requestId": id, "accepted": true}))
	case "agent_permission_response":
		response, _ := msg["response"].(map[string]any)
		deny, allow := response["behavior"] == "deny" && response["message"] != "", response["behavior"] == "allow"
		if id == "" || msg["agentId"] == "" || !deny && !allow {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "invalid permission response"}))
			return
		}
		f.write(c, session("agent_permission_resolved", map[string]any{"requestId": id, "agentId": msg["agentId"], "resolution": response}))
	case "project.list.request":
		if f.projectsErr != "" {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": f.projectsErr, "code": "project_list_failed"}))
			return
		}
		f.write(c, session("project.list.response", map[string]any{"requestId": id, "projects": f.projects}))
	case "project.add.request":
		if msgErr := f.rpcErrors["project.add.request"]; msgErr != "" {
			f.write(c, session("project.add.response", map[string]any{"requestId": id, "project": nil, "error": msgErr}))
			return
		}
		cwd := str("cwd")
		var existing map[string]any
		for _, p := range f.projects {
			if p["projectRootPath"] == cwd {
				existing = p
				break
			}
		}
		if existing == nil {
			f.nextID++
			name := cwd
			if i := strings.LastIndex(cwd, "/"); i >= 0 && i+1 < len(cwd) {
				name = cwd[i+1:]
			}
			existing = map[string]any{
				"projectId":          fmt.Sprintf("prj_%d", f.nextID),
				"projectDisplayName": name,
				"projectKind":        "git",
				"projectRootPath":    cwd,
			}
			f.projects = append(f.projects, existing)
		}
		f.write(c, session("project.add.response", map[string]any{"requestId": id, "project": existing, "error": nil}))
	case "refresh_providers_snapshot_request":
		var provs []string
		if raw, ok := msg["providers"].([]any); ok {
			for _, v := range raw {
				if s, ok := v.(string); ok {
					provs = append(provs, s)
				}
			}
		}
		if fn := f.onRefreshCatalog; fn != nil {
			f.mu.Unlock()
			fn(provs)
			f.mu.Lock()
		}
		f.write(c, session("refresh_providers_snapshot_response", map[string]any{"requestId": id, "acknowledged": true}))
	case "daemon.get_status.request":
		if f.statusErr != "" {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": f.statusErr, "code": "boom"}))
			return
		}
		f.write(c, session("daemon.get_status.response", map[string]any{"requestId": id, "listen": "0.0.0.0:6767", "pid": 42,
			"serverId": "srv_test", "startedAt": "2026-11-08T07:00:00.000Z", "version": "0.15.3",
			"providers": f.statusProvidersLocked()}))
	case "get_providers_snapshot_request":
		f.write(c, session("get_providers_snapshot_response", map[string]any{"requestId": id, "entries": f.catalogLocked(),
			"generatedAt": "2026-11-08T07:00:00.000Z"}))
	case "fetch_agents_request":
		entries, page := pageOf(f.listedAgents(msg), msg)
		for i := range entries {
			entries[i] = map[string]any{"agent": entries[i], "project": map[string]any{}}
		}
		payload := map[string]any{"requestId": id, "entries": entries, "pageInfo": page}
		if f.onAgentPage != nil {
			f.onAgentPage(payload)
		}
		f.write(c, session("fetch_agents_response", payload))
	case "fetch_agent_timeline_request":
		f.write(c, session("fetch_agent_timeline_response", f.timelinePage(id, msg)))
	case "fetch_workspaces_request":
		entries, page := pageOf(f.workspaces, msg)
		f.write(c, session("fetch_workspaces_response", map[string]any{"requestId": id, "entries": entries, "pageInfo": page,
			"emptyProjects": []any{}}))
	default:
		if f.change(c, id, msg) || f.schedule(c, id, msg) || f.diff(c, id, msg) {
			return
		}
		f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "unknown request"}))
	}
}

// change answers the requests that change the daemon, as Paseo 0.15 does; false for any other.
// Created and archived workspaces and agents are pushed to every connection. Called with f.mu held.
func (f *Daemon) change(c *websocket.Conn, id string, msg map[string]any) bool {
	str := func(k string) string { s, _ := msg[k].(string); return s }
	key := str("idempotencyKey")
	switch msg["type"] {
	case "creation.subscribe.request":
		var snapshot map[string]any
		if w := f.created[key]; w != nil && w["workspaceKind"] != nil && str("kind") == "workspace" {
			snapshot = map[string]any{"phase": "completed", "workspace": w}
		}
		f.write(c, session("creation.subscribe.response", map[string]any{"requestId": id, "snapshot": snapshot, "error": nil}))
	case "workspace.create.request":
		if w, ok := f.created[key]; ok && key != "" {
			if f.createdRequest[key] != creationRequest(msg) {
				f.write(c, session("workspace.create.response", map[string]any{"requestId": id, "workspace": nil, "error": "workspace_request_key_conflict"}))
				return true
			}
			f.write(c, session("workspace.create.response", map[string]any{"requestId": id, "workspace": w, "setupTerminalId": nil, "error": nil}))
			return true
		}
		src, _ := msg["source"].(map[string]any)
		dir, _ := src["path"].(string)
		kind := "directory"
		if src["kind"] == "worktree" {
			cwd, _ := src["cwd"].(string)
			branch, _ := src["branchName"].(string)
			dir, kind = cwd+"-worktrees/"+branch, "worktree"
			if base, _ := src["baseBranch"].(string); f.gitWorktrees {
				if err := addWorktree(cwd, dir, branch, base); err != nil {
					f.write(c, session("workspace.create.response", map[string]any{"requestId": id, "workspace": nil, "setupTerminalId": nil, "error": err.Error()}))
					return true
				}
			}
		}
		if dir == "" {
			f.write(c, session("workspace.create.response", map[string]any{"requestId": id, "workspace": nil, "setupTerminalId": nil,
				"error": "A source path is required"}))
			return true
		}
		f.nextID++
		w := Workspace(fmt.Sprintf("wks_%016x", f.nextID), kind, "done")
		w["workspaceDirectory"] = dir
		if t := str("title"); t != "" {
			w["name"], w["title"] = t, t
		}
		f.workspaces = append(f.workspaces, w)
		f.remember(key, msg, w)
		f.pushLocked("workspace_update", map[string]any{"kind": "upsert", "workspace": w})
		f.write(c, session("workspace.create.response", map[string]any{"requestId": id, "workspace": w, "setupTerminalId": nil, "error": nil}))
	case "agent.create.request":
		if prev, ok := f.createdRequest[key]; ok && key != "" {
			if prev != creationRequest(msg) {
				// Paseo keys a creation to its request: a different one under the same key is refused
				f.write(c, session("agent.create.response", map[string]any{"requestId": id, "agent": nil, "error": "agent_request_key_conflict"}))
				return true
			}
			if a, made := f.created[key]; made {
				f.write(c, session("agent.create.response", map[string]any{"requestId": id, "agent": a, "error": nil}))
				return true
			}
		}
		if f.refuseCreateAgent != nil {
			if refusal := f.refuseCreateAgent(msg); refusal != "" {
				if key != "" {
					if f.createdRequest == nil {
						f.createdRequest = map[string]string{}
					}
					f.createdRequest[key] = creationRequest(msg)
				}
				f.write(c, session("agent.create.response", map[string]any{"requestId": id, "agent": nil, "error": refusal}))
				return true
			}
		}
		cfg, _ := msg["config"].(map[string]any)
		provider, _ := cfg["provider"].(string)
		cwd, _ := cfg["cwd"].(string)
		if _, ok := msg["labels"].(map[string]any); !ok || cwd == "" {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "Invalid message"}))
			return true
		}
		if !slices.Contains([]string{"claude", "codex", "antigravity", "opencode", "pi"}, provider) {
			f.write(c, session("agent.create.response", map[string]any{"requestId": id, "agent": nil,
				"error": "Unknown provider: " + provider}))
			return true
		}
		f.nextID++
		ws := str("workspaceId")
		if ws == "" {
			ws = "wks_for_" + cwd
		}
		a := Agent(fmt.Sprintf("agent-%d", f.nextID), ws, "running")
		a["cwd"], a["provider"], a["labels"] = cwd, provider, msg["labels"]
		if t, _ := cfg["title"].(string); t != "" {
			a["title"] = t
		}
		if m, _ := cfg["model"].(string); m != "" {
			a["model"] = m
		}
		if f.live {
			f.startLocked(a)
		}
		f.agents = append(f.agents, a)
		f.remember(key, msg, a)
		f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": a, "project": map[string]any{}})
		if lost := f.loseCreateReply; lost != nil {
			if *lost != "" {
				f.write(c, session("agent.create.response", map[string]any{"requestId": id, "agent": nil, "error": *lost}))
			}
			return true
		}
		f.write(c, session("agent.create.response", map[string]any{"requestId": id, "agent": a, "error": nil}))
	case "import_agent_request":
		provider, handle := str("providerId"), str("providerHandleId")
		if provider == "antigravity" && !strings.HasPrefix(handle, "plugin:") {
			f.write(c, session("status", map[string]any{"requestId": id, "status": "agent_create_failed", "error": "Invalid plugin provider persistence handle"}))
			return true
		}
		var patch map[string]any
		var entries []map[string]any
		if fn := f.importAgent; fn != nil {
			var refusal string
			if patch, entries, refusal = fn(msg); refusal != "" {
				f.write(c, session("status", map[string]any{"requestId": id, "status": "agent_create_failed", "error": refusal}))
				return true
			}
		}
		f.nextID++
		a := Agent(fmt.Sprintf("agent-%d", f.nextID), str("workspaceId"), "idle")
		a["cwd"], a["provider"], a["labels"], a["currentModeId"] = str("cwd"), provider, msg["labels"], "default"
		a["persistence"] = map[string]any{"sessionId": handle}
		maps.Copy(a, patch)
		f.agents = append(f.agents, a)
		if f.timelines == nil {
			f.timelines = map[string]timeline{}
		}
		f.timelines[fmt.Sprint(a["id"])] = timeline{"e-" + fmt.Sprint(a["id"]), entries} // as writeLocked's
		f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": a, "project": map[string]any{}})
		f.write(c, session("status", map[string]any{"requestId": id, "status": "agent_resumed", "agentId": a["id"], "timelineSize": len(entries), "agent": a}))
	case "set_agent_model_request", "set_agent_thinking_request", "set_agent_mode_request":
		i := f.find(f.agents, str("agentId"))
		if i < 0 {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "Request failed: Agent not found", "code": "handler_error"}))
			return true
		}
		typ := str("type")
		for from, to := range map[string]string{"modelId": "model", "thinkingOptionId": "thinkingOptionId", "modeId": "currentModeId"} {
			if v := str(from); v != "" {
				f.agents[i][to] = v
			}
		}
		f.write(c, session(strings.TrimSuffix(typ, "request")+"response", map[string]any{"requestId": id, "agentId": str("agentId"), "accepted": true, "error": nil}))
	case "archive_workspace_request":
		ws := str("workspaceId")
		i := f.find(f.workspaces, ws)
		if i < 0 {
			f.write(c, session("archive_workspace_response", map[string]any{"requestId": id, "workspaceId": ws, "archivedAt": nil,
				"error": "Workspace not found: " + ws}))
			return true
		}
		if f.archivedWorkspaces == nil {
			f.archivedWorkspaces = map[string]map[string]any{}
			f.missingWorktrees = map[string]bool{}
		}
		f.archivedWorkspaces[ws] = f.workspaces[i]
		f.missingWorktrees[ws] = f.workspaces[i]["workspaceKind"] == "worktree"
		f.workspaces = slices.Delete(f.workspaces, i, i+1)
		f.pushLocked("workspace_update", map[string]any{"kind": "remove", "id": ws})
		f.write(c, session("archive_workspace_response", map[string]any{"requestId": id, "workspaceId": ws,
			"archivedAt": "2026-11-08T12:00:00.000Z", "error": nil}))
	case "workspace.title.set.request":
		ws := str("workspaceId")
		i := f.find(f.workspaces, ws)
		if i < 0 {
			f.write(c, session("workspace.title.set.response", map[string]any{"requestId": id, "workspaceId": ws, "accepted": false,
				"title": nil, "error": "Workspace not found"}))
			return true
		}
		f.workspaces[i]["title"] = msg["title"]
		f.pushLocked("workspace_update", map[string]any{"kind": "upsert", "workspace": f.workspaces[i]})
		f.write(c, session("workspace.title.set.response", map[string]any{"requestId": id, "workspaceId": ws, "accepted": true,
			"title": msg["title"], "error": nil}))
	case "fetch_agent_request", "refresh_agent_request":
		ag := str("agentId")
		var a map[string]any
		if i := f.find(f.agents, ag); i >= 0 {
			a = f.agents[i]
		} else {
			a = f.archivedAgents[ag]
		}
		if msg["type"] == "fetch_agent_request" {
			f.write(c, session("fetch_agent_response", map[string]any{"requestId": id, "agent": a}))
		} else if a == nil {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "Agent not found: " + ag}))
		} else if f.missingWorktrees[fmt.Sprint(a["workspaceId"])] {
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "Workspace directory is missing"}))
		} else {
			delete(a, "archivedAt")
			if a["status"] == "closed" {
				a["status"] = "idle"
			}
			if f.find(f.agents, ag) < 0 {
				f.agents = append(f.agents, a)
			}
			f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": a})
			f.write(c, session("status", map[string]any{"requestId": id, "status": "agent_refreshed", "agentId": ag}))
		}
	case "update_agent_request", "send_agent_message_request", "cancel_agent_request", "archive_agent_request":
		ag := str("agentId")
		i := f.find(f.agents, ag)
		if i < 0 {
			// the daemon throws for an unknown agent, which reaches the client as an rpc_error
			f.write(c, session("rpc_error", map[string]any{"requestId": id, "requestType": msg["type"],
				"error": "Request failed: Agent not found: " + ag, "code": "handler_error"}))
			return true
		}
		switch msg["type"] {
		case "update_agent_request":
			if _, ok := msg["name"]; ok {
				f.agents[i]["title"] = msg["name"]
			}
			if patch, ok := msg["labels"].(map[string]any); ok {
				labels, _ := f.agents[i]["labels"].(map[string]any)
				merged := map[string]any{}
				maps.Copy(merged, labels)
				maps.Copy(merged, patch)
				f.agents[i]["labels"] = merged
				f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": f.agents[i]})
			}
			f.write(c, session("update_agent_response", map[string]any{"requestId": id, "agentId": ag, "ok": true, "error": nil}))
		case "send_agent_message_request":
			if f.missingWorktrees[fmt.Sprint(f.agents[i]["workspaceId"])] {
				f.write(c, session("rpc_error", map[string]any{"requestId": id, "error": "Working directory does not exist"}))
				return true
			}
			if b, ok := msg["activeTurnBehavior"]; ok && b != "steer" && b != "interrupt" { // the daemon's schema refuses it
				f.write(c, session("rpc_error", map[string]any{"requestId": id, "requestType": msg["type"],
					"error": "Invalid message", "code": "invalid_message"}))
				return true
			}
			if f.live && f.hasMessageLocked(ag, msg["messageId"]) { // a repeat of one it has changes nothing
				f.write(c, session("send_agent_message_response", map[string]any{"requestId": id, "agentId": ag, "accepted": true, "error": nil}))
				return true
			}
			// a message starts a turn (or joins the running one)
			f.agents[i]["status"] = "running"
			// Only a client's message sets this: the daemon records an agent's, or a notice that a
			// sub-agent finished, as a tool call (measured on Paseo 0.21.6).
			f.agents[i]["lastUserMessageAt"] = time.Now().UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
			if f.live {
				f.writeLocked(ag, map[string]any{"type": "user_message", "text": msg["text"], "clientMessageId": msg["messageId"]}, false)
				f.agents[i]["updatedAt"] = f.now()
			}
			f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": f.agents[i]})
			f.write(c, session("send_agent_message_response", map[string]any{"requestId": id, "agentId": ag, "accepted": true, "error": nil}))
		case "cancel_agent_request":
			// The daemon interrupts a running turn, and does nothing to an agent that runs none.
			if on := f.onCancel; on != nil {
				f.mu.Unlock()
				stops := on(ag)
				f.mu.Lock()
				if i = f.find(f.agents, ag); i < 0 || !stops {
					f.write(c, session("rpc_error", map[string]any{"requestId": id, "requestType": msg["type"],
						"error": "Request failed: no active run was cancelled", "code": "handler_error"}))
					return true
				}
			}
			if f.agents[i]["status"] == "running" || f.agents[i]["status"] == "initializing" {
				f.agents[i]["status"] = "idle"
				f.pushLocked("agent_update", map[string]any{"kind": "upsert", "agent": f.agents[i]})
			}
			f.write(c, session("cancel_agent_response", map[string]any{"requestId": id, "agentId": ag, "agent": f.agents[i], "error": nil}))
		case "archive_agent_request":
			if f.archivedAgents == nil {
				f.archivedAgents = map[string]map[string]any{}
			}
			f.agents[i]["archivedAt"] = "2026-11-08T12:00:00.000Z"
			f.archivedAgents[ag] = f.agents[i]
			f.agents = slices.Delete(f.agents, i, i+1)
			f.pushLocked("agent_update", map[string]any{"kind": "remove", "agentId": ag})
			f.write(c, session("agent_archived", map[string]any{"requestId": id, "agentId": ag, "archivedAt": "2026-11-08T12:00:00.000Z"}))
		}
	default:
		return false
	}
	return true
}

// creationRequest fingerprints creations for replay, excluding the delivery's request ID.
func creationRequest(msg map[string]any) string {
	m := maps.Clone(msg)
	delete(m, "requestId")
	b, _ := json.Marshal(m)
	return string(b)
}

func (f *Daemon) remember(key string, msg, v map[string]any) {
	if key == "" {
		return
	}
	if f.created == nil {
		f.created = map[string]map[string]any{}
		f.createdRequest = map[string]string{}
	}
	f.created[key] = v
	f.createdRequest[key] = creationRequest(msg)
}

func (f *Daemon) find(items []map[string]any, id string) int {
	return slices.IndexFunc(items, func(m map[string]any) bool { return m["id"] == id })
}

func (f *Daemon) pushLocked(typ string, payload map[string]any) {
	for _, c := range f.conns {
		f.write(c, session(typ, payload))
	}
}

// listedAgents is what a fetch_agents_request lists, as Paseo 0.21's daemon does: unarchived
// agents only, unless that page's filter asks for archived ones (includeArchived, or archivedOnly
// for archived ones alone). Each page is filtered by its own request, so a page that does not ask
// lists none, whatever an earlier page asked. Agents archived with archive_agent_request follow
// the rest, by id. A labels filter keeps the agents that have every label it names with exactly its
// value, before the list is cut into pages (measured on Paseo 0.15.3, 0.18.2 and 0.22.4). Called
// with f.mu held.
func (f *Daemon) listedAgents(msg map[string]any) []map[string]any {
	filter, _ := msg["filter"].(map[string]any)
	only := filter["archivedOnly"] == true
	include := only || filter["includeArchived"] == true
	out := []map[string]any{}
	for _, a := range f.agents {
		if archived := a["archivedAt"] != nil; archived && include || !archived && !only {
			out = append(out, a)
		}
	}
	if include {
		for _, id := range slices.Sorted(maps.Keys(f.archivedAgents)) {
			if a, ok := f.archivedAgents[id]; ok && a != nil && f.find(f.agents, id) < 0 {
				out = append(out, a)
			}
		}
	}
	want, _ := filter["labels"].(map[string]any)
	if f.ignoreLabelFilter {
		want = nil
	}
	return slices.DeleteFunc(out, func(a map[string]any) bool {
		labels, _ := a["labels"].(map[string]any)
		for k, v := range want {
			if got, ok := labels[k]; !ok || got != v {
				return true
			}
		}
		return false
	})
}

// pageOf serves items in pages of the request's limit, with the next index as the cursor.
func pageOf(items []map[string]any, msg map[string]any) ([]map[string]any, map[string]any) {
	page, _ := msg["page"].(map[string]any)
	limit := len(items)
	if l, ok := page["limit"].(float64); ok && int(l) > 0 {
		limit = int(l)
	}
	start := 0
	if c, ok := page["cursor"].(string); ok {
		start, _ = strconv.Atoi(c)
	}
	end := min(start+limit, len(items))
	out := append([]map[string]any{}, items[start:end]...) // an empty page is [], never null
	info := map[string]any{"hasMore": end < len(items), "nextCursor": nil, "prevCursor": nil}
	if end < len(items) {
		info["nextCursor"] = strconv.Itoa(end)
	}
	return out, info
}

func (f *Daemon) write(c *websocket.Conn, v any) {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Write(ctx, websocket.MessageText, b)
}

// Push sends a session message (agent_update, workspace_update, ...) to every connection.
func (f *Daemon) Push(typ string, payload map[string]any) {
	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()
	for _, c := range conns {
		f.write(c, session(typ, payload))
	}
}

func (f *Daemon) DropAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.Close(websocket.StatusGoingAway, "restarting")
	}
	f.conns = nil
}

func (f *Daemon) Requests(typ string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, r := range f.requests {
		if r["type"] == typ {
			out = append(out, r)
		}
	}
	return out
}

func session(typ string, payload map[string]any) map[string]any {
	return map[string]any{"type": "session", "message": map[string]any{"type": typ, "payload": payload}}
}

// Agent is an agent snapshot as the daemon sends it, in workspace, with a field (persistence
// metadata) a reader must never copy.
func Agent(id, workspace, status string) map[string]any {
	return map[string]any{"id": id, "title": "Agent " + id, "provider": "claude", "model": "claude-opus-5-5",
		"runtimeInfo": map[string]any{"model": nil, "provider": "claude"}, "thinkingOptionId": "medium",
		"effectiveThinkingOptionId": "medium", "status": status, "cwd": "/w/" + workspace, "workspaceId": workspace,
		"createdAt": "2026-11-08T10:00:00.000Z", "updatedAt": "2026-11-08T11:00:00.000Z",
		"lastUserMessageAt": "2026-11-08T10:30:00.000Z", "archivedAt": nil, "requiresAttention": false,
		"attentionReason": nil, "labels": map[string]any{"paseo.parent-agent-id": "parent-1", "secret-looking": "x"},
		"persistence": map[string]any{"metadata": map[string]any{"daemonAppendSystemPrompt": "never copied"}}}
}

func Workspace(id, kind, status string) map[string]any {
	return map[string]any{"id": id, "name": "ws " + id, "title": nil, "workspaceKind": kind, "status": status,
		"workspaceDirectory": "/w/" + id, "projectDisplayName": "example/app", "projectRootPath": "/w/app",
		"createdAt": "2026-11-08T09:00:00.000Z", "activityAt": nil, "lastUserMessageAt": "2026-11-08T10:30:00.000Z",
		"archivingAt": nil, "background": false,
		"gitRuntime": map[string]any{"currentBranch": "feature/x", "isDirty": true}, "diffStat": map[string]any{"additions": 12, "deletions": 3}}
}

// validFetch checks a fetch request's sort keys and page limit as the daemon's schema does.
func validFetch(msg map[string]any) bool {
	keys := map[string][]string{
		"fetch_agents_request":     {"status_priority", "created_at", "updated_at", "title"},
		"fetch_workspaces_request": {"status_priority", "activity_at", "name", "project_id"},
	}[fmt.Sprint(msg["type"])]
	if keys == nil {
		return true
	}
	sorts, _ := msg["sort"].([]any)
	for _, s := range sorts {
		k := fmt.Sprint(s.(map[string]any)["key"])
		if !slices.Contains(keys, k) {
			return false
		}
	}
	if page, ok := msg["page"].(map[string]any); ok {
		if l, _ := page["limit"].(float64); l > 200 || l < 1 {
			return false
		}
	}
	return true
}

// timelinePage answers a timeline fetch: tail (everything) or the entries starting after a cursor.
// A cursor from another epoch is stale: the daemon answers with the whole timeline and reset set.
func (f *Daemon) timelinePage(id string, msg map[string]any) map[string]any {
	agent, _ := msg["agentId"].(string)
	tl, ok := f.timelines[agent]
	if !ok {
		e := "agent not found"
		return map[string]any{"requestId": id, "agentId": agent, "entries": []any{}, "error": e, "epoch": "",
			"window": map[string]any{"minSeq": 0, "maxSeq": 0, "nextSeq": 0}}
	}
	after, reset := -1, false
	if cur, ok := msg["cursor"].(map[string]any); ok && msg["direction"] == "after" {
		if cur["epoch"] != tl.epoch {
			reset = true
		} else {
			after = int(cur["seq"].(float64))
		}
	}
	entries := []any{}
	for _, e := range tl.entries {
		if after < 0 || e["seqStart"].(int) > after {
			entries = append(entries, e)
		}
	}
	return map[string]any{"requestId": id, "agentId": agent, "agent": nil, "direction": msg["direction"], "projection": "projected",
		"epoch": tl.epoch, "reset": reset, "staleCursor": reset, "gap": false, "hasOlder": false, "hasNewer": false,
		"window": map[string]any{"minSeq": 1, "maxSeq": 1, "nextSeq": 2}, "startCursor": nil, "endCursor": nil,
		"entries": entries, "error": nil}
}

// Stream sends an agent_stream timeline event for agent (item at seq) to each connection
// subscribed to its timeline, as the daemon does while the agent works.
func (f *Daemon) Stream(agent string, seq int, item map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for sub, s := range f.timelineSubs {
		if !s.agents[agent] {
			continue
		}
		f.write(s.conn, session("agent_stream", map[string]any{"subscriptionId": sub, "agentId": agent, "seq": seq, "epoch": "e1",
			"timestamp": "2026-11-08T10:00:00.000Z", "event": map[string]any{"type": "timeline", "provider": "claude", "item": item}}))
	}
}

// TimelineSubscriptions is each subscription's agents, sorted, as one string each.
func (f *Daemon) TimelineSubscriptions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.timelineSubs {
		var ids []string
		for id := range s.agents {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		out = append(out, strings.Join(ids, ","))
	}
	sort.Strings(out)
	return out
}
