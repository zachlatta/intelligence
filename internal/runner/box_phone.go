package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// ServePhone is opt-in. Bind only to this machine's tailnet address, and
// match the transport peer's stable device ID, never a forwarded header.
func (h *BoxHost) ServePhone(ctx context.Context, name, node string) error {
	if node == "" {
		return errors.New("no phone enrolled")
	}
	ip, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(string(ip)))
	if err != nil || !addr.Is4() || addr.IsUnspecified() || addr.IsLoopback() {
		return errors.New("no private device address")
	}
	l, err := net.Listen("tcp4", net.JoinHostPort(addr.String(), "6768"))
	if err != nil {
		return err
	}
	defer l.Close()
	allowed := func(ctx context.Context, remote string) bool {
		peer, err := netip.ParseAddrPort(remote)
		if err != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		data, err := exec.CommandContext(ctx, "tailscale", "whois", "--json", peer.Addr().String()).Output()
		var result struct{ Node struct{ StableID string } }
		return err == nil && json.Unmarshal(data, &result) == nil && result.Node.StableID == node
	}
	srv := http.Server{Handler: &phoneServer{name: name, allowed: allowed, sources: h.phoneSources}, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	return srv.Serve(l)
}

type phoneSource func(context.Context) (*paseo.Client, error)

func (h *BoxHost) phoneSources() map[string]phoneSource {
	h.mu.Lock()
	defer h.mu.Unlock()
	sources := map[string]phoneSource{}
	for id, p := range h.live {
		if p.r.st.personal == "" {
			continue
		}
		sources[fmt.Sprintf("%s-%d", id, p.r.st.Generation)] = func(ctx context.Context) (*paseo.Client, error) {
			if h.instance(id) != p {
				return nil, ErrNoRun
			}
			return dialBoxPaseo(ctx, filepath.Join(p.r.dir, "io"))
		}
	}
	return sources
}

type phoneServer struct {
	name    string
	allowed func(context.Context, string) bool
	sources func() map[string]phoneSource
}
type phoneMessage struct {
	Type, RequestID, AgentID, Direction, SubscriptionID string
	AgentIDs                                            []string
	Cursor                                              *paseo.Cursor
}
type phonePayload = map[string]any

func (s *phoneServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ws" || r.Header.Get("Origin") != "" || !s.allowed(r.Context(), r.RemoteAddr) {
		http.Error(w, "unpaired", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var hello struct {
		Type            string
		ProtocolVersion int
	}
	first, stop := context.WithTimeout(ctx, 10*time.Second)
	err = wsjson.Read(first, conn, &hello)
	stop()
	if err != nil || hello.Type != "hello" || hello.ProtocolVersion != paseo.ProtocolVersion {
		return
	}
	send := func(kind string, p phonePayload) {
		write, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		if wsjson.Write(write, conn, phonePayload{"type": "session", "message": phonePayload{"type": kind, "payload": p}}) != nil {
			cancel()
		}
	}
	send("status", phonePayload{"status": "server_info", "serverId": "boxes-" + s.name, "hostname": s.name + " boxes", "protocolVersion": paseo.ProtocolVersion, "version": "0.23.1", "features": phonePayload{"ownedSubscriptions": true}})
	sources := s.sources()
	clients := map[string]*paseo.Client{}
	for prefix, dial := range sources {
		timeout, stop := context.WithTimeout(ctx, 5*time.Second)
		c, err := dial(timeout)
		stop()
		if err != nil {
			continue
		}
		clients[prefix] = c
		defer c.Close()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-c.Done():
					cancel()
					return
				case <-c.TimelineStreamDropped():
					cancel()
					return
				case e := <-c.TimelineStreamEvents():
					if e.Item == nil {
						continue
					}
					send("agent_stream", phonePayload{"subscriptionId": "timeline", "agentId": prefix + "/" + e.AgentID, "epoch": e.Epoch, "seq": e.Seq, "timestamp": e.Timestamp, "event": phonePayload{"type": "timeline", "provider": e.Provider, "turnId": e.TurnID, "item": e.Item}})
				}
			}
		}()
	}
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				current := s.sources()
				if !s.allowed(ctx, r.RemoteAddr) || len(current) != len(clients) {
					cancel()
					return
				}
				for id := range clients {
					if current[id] == nil {
						cancel()
						return
					}
				}
			}
		}
	}()
	subscriptions := map[string]string{}
	for ctx.Err() == nil {
		var envelope struct {
			Type    string
			Message phoneMessage
		}
		if wsjson.Read(ctx, conn, &envelope) != nil || envelope.Type != "session" {
			return
		}
		msg := envelope.Message
		deadline, stop := context.WithTimeout(ctx, 15*time.Second)
		kind, data := phoneRead(deadline, clients, subscriptions, msg)
		stop()
		data["requestId"] = msg.RequestID
		send(kind, data)
	}
}

func phoneWorkspaceID(prefix string, a paseo.Agent) string {
	id := a.WorkspaceID
	if id == "" {
		id = a.Cwd
	}
	return prefix + "/" + id
}

func phoneProject(prefix string, a paseo.Agent) phonePayload {
	return phonePayload{"projectKey": prefix, "projectName": prefix, "workspaceName": filepath.Base(a.Cwd),
		"checkout": phonePayload{"cwd": a.Cwd, "isGit": false, "currentBranch": nil, "remoteUrl": nil, "isPaseoOwnedWorktree": false, "mainRepoRoot": nil}}
}

func phoneAgent(prefix string, a paseo.Agent) phonePayload {
	return phonePayload{"id": prefix + "/" + a.ID, "workspaceId": phoneWorkspaceID(prefix, a), "title": prefix[:min(8, len(prefix))] + " · " + a.Title, "provider": a.Provider, "model": a.Model, "cwd": a.Cwd,
		"createdAt": a.CreatedAt, "updatedAt": a.UpdatedAt, "lastUserMessageAt": a.LastUserMessageAt, "status": a.Status, "currentModeId": nil,
		"availableModes": []any{}, "pendingPermissions": []any{}, "persistence": nil, "labels": phonePayload{},
		"capabilities": phonePayload{"supportsStreaming": true, "supportsSessionPersistence": false, "supportsDynamicModes": false, "supportsMcpServers": false, "supportsReasoningStream": true, "supportsToolInvocations": false}}
}

// Decode into a small value type and construct the response from scratch.
// No caller-supplied message ever reaches an owner socket.
func phoneRead(ctx context.Context, clients map[string]*paseo.Client, subs map[string]string, m phoneMessage) (string, phonePayload) {
	page := phonePayload{"nextCursor": nil, "prevCursor": nil, "hasMore": false}
	switch m.Type {
	case "ping":
		now := time.Now().UnixMilli()
		return "pong", phonePayload{"serverReceivedAt": now, "serverSentAt": now}
	case "fetch_workspaces_request", "fetch_agents_request":
		entries := []phonePayload{}
		seen := map[string]phonePayload{}
		for prefix, c := range clients {
			agents, err := c.Agents(ctx)
			if err != nil {
				continue
			}
			for _, a := range agents {
				if a.Status == "closed" {
					continue
				}
				if m.Type == "fetch_agents_request" {
					entries = append(entries, phonePayload{"agent": phoneAgent(prefix, a), "project": phoneProject(prefix, a)})
					continue
				}
				id := phoneWorkspaceID(prefix, a)
				workspace := seen[id]
				if workspace == nil {
					workspace = phonePayload{"id": id, "projectId": prefix, "projectDisplayName": prefix, "projectRootPath": a.Cwd, "workspaceDirectory": a.Cwd,
						"projectKind": "directory", "workspaceKind": "directory", "name": filepath.Base(a.Cwd), "status": "done", "activityAt": a.UpdatedAt, "gitRuntime": nil, "githubRuntime": nil}
					entries = append(entries, workspace)
					seen[id] = workspace
				}
				if a.Status == "running" {
					workspace["status"] = "running"
				}
			}
		}
		if m.Type == "fetch_workspaces_request" {
			return "fetch_workspaces_response", phonePayload{"entries": entries, "emptyProjects": []any{}, "pageInfo": page}
		}
		return "fetch_agents_response", phonePayload{"entries": entries, "pageInfo": page}
	case "fetch_agent_request", "fetch_agent_timeline_request":
		prefix, id, _ := strings.Cut(m.AgentID, "/")
		c := clients[prefix]
		if c == nil {
			break
		}
		agents, err := c.Agents(ctx)
		if err != nil {
			break
		}
		for _, a := range agents {
			if a.ID != id || a.Status == "closed" {
				continue
			}
			if m.Type == "fetch_agent_request" {
				return "fetch_agent_response", phonePayload{"agent": phoneAgent(prefix, a), "project": phoneProject(prefix, a), "error": nil}
			}
			if m.Direction == "" {
				m.Direction = "tail"
			}
			var after *paseo.Cursor
			if m.Direction == "after" {
				after = m.Cursor
			}
			timeline, err := c.Timeline(ctx, id, after)
			if err != nil {
				break
			}
			lo, hi := 0, 0
			entries := make([]phonePayload, 0, len(timeline.Entries))
			for i, e := range timeline.Entries {
				if i == 0 {
					lo = e.SeqStart
				}
				hi = e.SeqEnd
				entries = append(entries, phonePayload{"seqStart": e.SeqStart, "seqEnd": e.SeqEnd, "item": e.Item, "timestamp": e.Timestamp, "turnId": e.TurnID, "provider": e.Provider,
					"collapsed": []string{}, "sourceSeqRanges": []phonePayload{{"startSeq": e.SeqStart, "endSeq": e.SeqEnd}}})
			}
			return "fetch_agent_timeline_response", phonePayload{"agentId": m.AgentID, "agent": phoneAgent(prefix, a), "direction": m.Direction, "projection": "projected", "epoch": timeline.Epoch, "entries": entries,
				"reset": timeline.Reset, "staleCursor": timeline.Reset, "gap": false, "hasOlder": false, "hasNewer": false, "startCursor": nil, "endCursor": nil, "error": nil, "window": phonePayload{"minSeq": lo, "maxSeq": hi, "nextSeq": hi + 1}}
		}
	case "agent.timeline.set_subscription.request", "subscription.release.request":
		for prefix, sub := range subs {
			_ = clients[prefix].ReleaseSubscription(ctx, sub)
			delete(subs, prefix)
		}
		if m.Type == "subscription.release.request" {
			return "subscription.release.response", phonePayload{"subscriptionId": m.SubscriptionID, "released": true}
		}
		ids := []string{}
		for prefix, c := range clients {
			var local []string
			agents, err := c.Agents(ctx)
			if err != nil {
				continue
			}
			visible := map[string]bool{}
			for _, a := range agents {
				visible[a.ID] = a.Status != "closed"
			}
			for _, key := range m.AgentIDs {
				if id, ok := strings.CutPrefix(key, prefix+"/"); ok && id != "" && visible[id] {
					local = append(local, id)
					ids = append(ids, key)
				}
			}
			if len(local) > 0 {
				sub, err := c.SubscribeTimelines(ctx, local)
				if err != nil {
					return "rpc_error", phonePayload{"error": "timeline unavailable"}
				}
				subs[prefix] = sub
			}
		}
		return "agent.timeline.set_subscription.response", phonePayload{"agentIds": ids, "subscriptionId": "timeline"}
	}
	return "rpc_error", phonePayload{"error": "read-only box viewer"}
}
