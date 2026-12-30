// Package paseo speaks the Paseo daemon's WebSocket protocol (version 1), for the reads a host
// reports: the daemon's status, its workspaces and its agents, kept current by pushed updates.
//
// The protocol is the daemon's own and is not published as stable; this follows what the daemon
// sends and accepts, checked against Paseo 0.15. It reads only the fields Intelligence stores:
// agent records can carry credentials in fields it never decodes (persistence metadata).
package paseo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const ProtocolVersion = 1

// ErrRejected is returned when the daemon refuses the hello (bad credential, incompatible protocol).
var ErrRejected = errors.New("paseo daemon rejected the connection")

type Target struct {
	URL string // ws://host:port/ws
	// Socket, when set, is a Unix socket every connection goes through instead of URL's host: a
	// V2 run container's daemon, which the host reaches only by the socket its container serves.
	Socket   string
	Token    string // the daemon's local credential; "" on an owner socket, which needs none
	ClientID string // a stable id for this client
}

// ServerInfo is what the daemon says about itself after the hello.
type ServerInfo struct {
	ServerID        string `json:"serverId"`
	Hostname        string `json:"hostname"`
	Version         string `json:"version"`
	ProtocolVersion int    `json:"protocolVersion"`
}

type DaemonStatus struct {
	Version   string     `json:"version"`
	Listen    string     `json:"listen"`
	PID       int        `json:"pid"`
	ServerID  string     `json:"serverId"`
	StartedAt time.Time  `json:"startedAt"`
	Providers []Provider `json:"providers"`
}

// Provider is an agent provider and whether the daemon can run it.
type Provider struct {
	Provider  string `json:"provider"`
	Available bool   `json:"available"`
	Error     string `json:"error"`
}

// Permission is the identity of a pending prompt. Of the tool's input it reads only what the host
// needs to recognise a read of the agent's own persisted tool output (PermissionInput); the rest,
// which can hold credentials, is never decoded, and none of it leaves the host.
type Permission struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input PermissionInput `json:"input"`
}

// PermissionInput is the part of a prompt's tool input the host reads: a Read's file and a Bash
// command.
type PermissionInput struct {
	FilePath string `json:"file_path"`
	Command  string `json:"command"`
}

// Persistence is the part of an agent's persistence handle Intelligence reads: the provider's
// session id (Claude's names its ~/.claude/projects/<project>/<session> directory). Its metadata,
// which can hold credentials, is never decoded.
type Persistence struct {
	SessionID string `json:"sessionId"`
}

type Agent struct {
	CurrentModeID      string                 `json:"currentModeId"`
	PendingPermissions []Permission           `json:"pendingPermissions"`
	ID                 string                 `json:"id"`
	Title              string                 `json:"title"`
	Provider           string                 `json:"provider"`
	Model              string                 `json:"model"`
	RuntimeInfo        struct{ Model string } `json:"runtimeInfo"`
	ThinkingOptionID   string                 `json:"thinkingOptionId"`
	EffectiveThinking  string                 `json:"effectiveThinkingOptionId"`
	Status             string                 `json:"status"` // running, idle, closed, error, ...
	Cwd                string                 `json:"cwd"`
	WorkspaceID        string                 `json:"workspaceId"`
	CreatedAt          time.Time              `json:"createdAt"`
	UpdatedAt          time.Time              `json:"updatedAt"`
	LastUserMessageAt  time.Time              `json:"lastUserMessageAt"`
	ArchivedAt         time.Time              `json:"archivedAt"`
	RequiresAttention  bool                   `json:"requiresAttention"`
	AttentionReason    string                 `json:"attentionReason"`
	BackgroundWork     BackgroundWork         `json:"backgroundWork"`
	WaitingOn          *int                   `json:"waitingOn"`
	Labels             map[string]string      `json:"labels"`
	Persistence        Persistence            `json:"persistence"`
	LastUsage          Usage                  `json:"lastUsage"`
}

type BackgroundWork struct {
	Count        int  `json:"count"` // includes heartbeats
	RunningCount *int `json:"runningCount"`
}

// WaitCount follows Paseo's getAgentWaitingOn. An explicit zero wins. Older
// daemons only report background work, sometimes without a running count.
func (a Agent) WaitCount() int {
	if a.WaitingOn != nil {
		return max(*a.WaitingOn, 0)
	}
	if a.BackgroundWork.RunningCount != nil {
		return max(*a.BackgroundWork.RunningCount, 0)
	}
	return max(a.BackgroundWork.Count, 0)
}

// Usage is what the daemon last heard from an agent's provider of its session's context: the tokens in it
// now, and the most its model takes. Either is 0 when the provider did not say, and both are once the
// daemon has closed the agent. The daemon's other counts add up a turn's requests, so they say nothing of it.
type Usage struct {
	ContextTokens float64 `json:"contextWindowUsedTokens"`
	ContextWindow float64 `json:"contextWindowMaxTokens"`
}

// ModelName is the model the agent runs: what its runtime reports, else what it was started with.
func (a Agent) ModelName() string {
	if a.RuntimeInfo.Model != "" && a.RuntimeInfo.Model != "default" {
		return a.RuntimeInfo.Model
	}
	return a.Model
}

func (a Agent) Thinking() string {
	if a.EffectiveThinking != "" {
		return a.EffectiveThinking
	}
	return a.ThinkingOptionID
}

func (a Agent) ParentAgentID() string { return a.Labels["paseo.parent-agent-id"] }

// SessionID is the provider's session id for the agent, or "" before it has one.
func (a Agent) SessionID() string { return a.Persistence.SessionID }

// NativeSessionID is the agent's provider-specific native UUID session id, or "" when it has none
// or its handle is not a recognized shape for its provider.
func (a Agent) NativeSessionID() string { return NativeSessionID(a.Provider, a.Persistence.SessionID) }

var nativeSessionUUIDRE = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

const (
	pluginSessionPrefix = "plugin:"
	maxPluginSessionLen = 4096
)

// NativeSessionID extracts a provider-specific native session UUID (lower-cased) from a Paseo
// agent's persistence.sessionId, returning "" for unrecognized providers or malformed/ambiguous
// values.
//
//   - claude, codex: bare canonical UUID only (no surrounding or interior whitespace).
//   - antigravity, gemini: bare canonical UUID or Paseo's exact v1 ACP plugin persistence envelope
//     `plugin:{"version":1,"data":{"sessionId":"<UUID>"}}`. Duplicate keys, differently cased keys
//     or duplicates, JSON-escaped field-name aliases, escaped UUID characters, non-canonical
//     whitespace inside or around the UUID, unknown fields, non-integer versions, and trailing
//     input are all rejected.
//
// It never reads persistence.metadata (which can carry credentials).
func NativeSessionID(provider, raw string) string {
	if len(raw) > maxPluginSessionLen || raw == "" {
		return ""
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	switch prov {
	case "claude", "codex":
		if nativeSessionUUIDRE.MatchString(raw) {
			return strings.ToLower(raw)
		}
		return ""
	case "antigravity", "gemini":
		if nativeSessionUUIDRE.MatchString(raw) {
			return strings.ToLower(raw)
		}
		if !strings.HasPrefix(raw, pluginSessionPrefix) {
			return ""
		}
		top, ok := parseStrictPluginObject(raw[len(pluginSessionPrefix):])
		if !ok || len(top) != 2 {
			return ""
		}
		verRaw, okV := top["version"]
		dataRaw, okD := top["data"]
		if !okV || !okD || verRaw != "1" {
			return ""
		}
		data, ok := parseStrictPluginObject(dataRaw)
		if !ok || len(data) != 1 {
			return ""
		}
		sessRaw, okS := data["sessionId"]
		if !okS || len(sessRaw) != 38 || sessRaw[0] != '"' || sessRaw[len(sessRaw)-1] != '"' || strings.ContainsRune(sessRaw, '\\') {
			return ""
		}
		uuid := sessRaw[1 : len(sessRaw)-1]
		if !nativeSessionUUIDRE.MatchString(uuid) {
			return ""
		}
		return strings.ToLower(uuid)
	default:
		return ""
	}
}

// parseStrictPluginObject parses a single JSON object with no trailing input, rejecting any
// JSON-escaped key names, control characters in keys, or duplicate keys (exact or case-folded).
// Values are returned as their raw trimmed JSON slices.
func parseStrictPluginObject(s string) (map[string]string, bool) {
	skipWS := func(i int) int {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		return i
	}
	i := skipWS(0)
	if i >= len(s) || s[i] != '{' {
		return nil, false
	}
	i = skipWS(i + 1)
	if i >= len(s) {
		return nil, false
	}
	out := map[string]string{}
	seenFold := map[string]bool{}
	if s[i] == '}' {
		return out, skipWS(i+1) == len(s)
	}
	for {
		// Key: plain unescaped JSON string literal.
		if i >= len(s) || s[i] != '"' {
			return nil, false
		}
		keyStart := i + 1
		i++
		for i < len(s) && s[i] != '"' {
			if s[i] == '\\' || s[i] < 0x20 {
				return nil, false
			}
			i++
		}
		if i >= len(s) {
			return nil, false
		}
		key := s[keyStart:i]
		fold := strings.ToLower(key)
		if seenFold[fold] {
			return nil, false
		}
		seenFold[fold] = true
		i = skipWS(i + 1)
		if i >= len(s) || s[i] != ':' {
			return nil, false
		}
		i = skipWS(i + 1)
		valStart := i
		valEnd, ok := scanStrictJSONValue(s, i)
		if !ok {
			return nil, false
		}
		out[key] = s[valStart:valEnd]
		i = skipWS(valEnd)
		if i >= len(s) {
			return nil, false
		}
		if s[i] == '}' {
			return out, skipWS(i+1) == len(s)
		}
		if s[i] != ',' {
			return nil, false
		}
		i = skipWS(i + 1)
	}
}

func scanStrictJSONValue(s string, i int) (int, bool) {
	if i >= len(s) {
		return 0, false
	}
	switch s[i] {
	case '"':
		i++
		for i < len(s) {
			if s[i] == '\\' {
				i += 2
				continue
			}
			if s[i] < 0x20 {
				return 0, false
			}
			if s[i] == '"' {
				return i + 1, true
			}
			i++
		}
		return 0, false
	case '{':
		depth := 0
		inStr := false
		for i < len(s) {
			c := s[i]
			if inStr {
				if c == '\\' {
					i += 2
					continue
				}
				if c == '"' {
					inStr = false
				}
				i++
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return 0, false
	default:
		start := i
		for i < len(s) && s[i] != ',' && s[i] != '}' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
			i++
		}
		if i == start {
			return 0, false
		}
		return i, true
	}
}

// Workspace is the part of a workspace descriptor Intelligence reads. A workspace is a directory, a
// local checkout or a git worktree that agents run in.
type Workspace struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Title             string    `json:"title"`
	Kind              string    `json:"workspaceKind"` // directory, local_checkout, worktree
	Status            string    `json:"status"`        // running, attention, done
	Directory         string    `json:"workspaceDirectory"`
	Project           string    `json:"projectDisplayName"`
	ProjectRoot       string    `json:"projectRootPath"`
	Background        bool      `json:"background"`
	CreatedAt         time.Time `json:"createdAt"`
	ActivityAt        time.Time `json:"activityAt"`
	LastUserMessageAt time.Time `json:"lastUserMessageAt"`
	ArchivingAt       time.Time `json:"archivingAt"`
	GitRuntime        *struct {
		CurrentBranch string `json:"currentBranch"`
		IsDirty       bool   `json:"isDirty"`
	} `json:"gitRuntime"`
	DiffStat *struct {
		Additions int `json:"additions"`
		Deletions int `json:"deletions"`
	} `json:"diffStat"`
}

// Branch is the workspace's checked-out branch, "" outside git.
func (w Workspace) Branch() string {
	if w.GitRuntime == nil {
		return ""
	}
	return w.GitRuntime.CurrentBranch
}

func (w Workspace) Dirty() bool { return w.GitRuntime != nil && w.GitRuntime.IsDirty }

// Additions and Deletions are the workspace's diff against its base.
func (w Workspace) Additions() int {
	if w.DiffStat == nil {
		return 0
	}
	return w.DiffStat.Additions
}

func (w Workspace) Deletions() int {
	if w.DiffStat == nil {
		return 0
	}
	return w.DiffStat.Deletions
}

// Event is one pushed update: exactly one field is set.
type Event struct {
	Agent            *Agent     // created or changed (archived agents arrive here with ArchivedAt set)
	AgentRemoved     string     // id of an agent gone from the daemon
	Workspace        *Workspace // created or changed
	WorkspaceRemoved string     // id of a workspace gone from the daemon
}

// TimelineStreamEvent is one pushed agent_stream event from the daemon. When Item is non-empty
// it carries the streamed timeline item directly so callers can forward it without re-fetching
// the full timeline; otherwise it signals that the timeline changed and should be re-read.
type TimelineStreamEvent struct {
	AgentID   string
	Epoch     string
	Seq       int
	Timestamp time.Time
	TurnID    string
	Provider  string
	Item      json.RawMessage
}

// Client is one connection to a daemon. Requests may run concurrently. Pushed updates arrive on
// Events; when the connection ends, Done closes and Err says why.
type Client struct {
	conn *websocket.Conn
	// streamEvents has each agent_stream event the daemon pushed for a subscribed timeline; a full
	// channel drops it and signals streamDropped so its reader rereads the timeline.
	streamEvents  chan TimelineStreamEvent
	streamDropped chan struct{}
	info          ServerInfo
	// updates holds the pushed updates the reader of Events has not taken yet, and deliver hands
	// them on: the connection's reader never waits for Events, so replies keep arriving.
	updates *updateQueue
	events  chan Event
	stall   time.Duration // how long deliver waits for Events to take an update
	nextID  atomic.Uint64
	// writing is held by the one request writing to the connection. A request waits for it under
	// its own context, then writes under writeTimeout alone: the websocket library closes the whole
	// connection when a write's context ends during the write, so a caller's context must never
	// reach it.
	writing chan struct{}

	mu      sync.Mutex
	pending map[string]chan reply
	done    chan struct{}
	err     error
}

type reply struct {
	payload json.RawMessage
	err     error
}

// Dial connects, sends the hello and waits for the daemon's server info.
func Dial(ctx context.Context, t Target) (*Client, error) {
	var opts *websocket.DialOptions
	if t.Socket != "" {
		sock := t.Socket
		opts = &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			}}}}
	}
	conn, _, err := websocket.Dial(ctx, t.URL, opts)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", t.URL, err)
	}
	conn.SetReadLimit(64 << 20)
	hello := map[string]any{
		"type": "hello", "clientId": t.ClientID, "clientType": "cli", "protocolVersion": ProtocolVersion,
		// opt in to explicit subscriptions: otherwise every running agent's timeline is streamed
		"capabilities": map[string]bool{"hello_rejection": true, "owned_subscriptions": true,
			"explicit_event_subscriptions": true, "selective_agent_timeline": true, "all_providers": true},
	}
	if t.Token != "" { // none on an owner socket (Paseo 0.22 and later), which admits its owner
		hello["auth"] = map[string]any{"kind": "localCredential", "token": t.Token}
	}
	if err := writeJSON(ctx, conn, hello); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("hello: %w", err)
	}
	c := &Client{conn: conn, writing: make(chan struct{}, 1), updates: newUpdateQueue(maxWaitingUpdates), events: make(chan Event), stall: updateStall, streamEvents: make(chan TimelineStreamEvent, 1024), streamDropped: make(chan struct{}, 1), pending: map[string]chan reply{}, done: make(chan struct{})}
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			conn.CloseNow()
			if s := websocket.CloseStatus(err); s >= 4000 {
				return nil, fmt.Errorf("%w: %v", ErrRejected, err)
			}
			return nil, fmt.Errorf("hello: %w", err)
		}
		var m struct {
			Type    string `json:"type"`
			Reason  string `json:"reason"`
			Message struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			} `json:"message"`
		}
		if err := json.Unmarshal(b, &m); err != nil {
			continue
		}
		if m.Type == "hello.rejected" {
			conn.CloseNow()
			return nil, fmt.Errorf("%w: %s", ErrRejected, m.Reason)
		}
		if m.Type == "session" && m.Message.Type == "status" {
			var info ServerInfo
			if err := json.Unmarshal(m.Message.Payload, &info); err == nil && info.ServerID != "" {
				c.info = info
				break
			}
		}
	}
	go c.read()
	go c.deliver()
	return c, nil
}

func (c *Client) Info() ServerInfo { return c.info }

// Events delivers pushed updates for the agents and workspaces this client fetched, in the order the
// daemon sent them. Updates wait for the reader without holding up the connection; while they
// wait, a newer one for the same agent or workspace replaces the waiting one and goes to the back
// (each carries the whole record, a removal included), so what waits is bounded by the agents and
// workspaces, not by how fast the daemon pushes. A reader that leaves an update untaken for
// updateStall, or lets more than maxWaitingUpdates agents and workspaces wait, is stuck: the
// connection ends and Err says why.
func (c *Client) Events() <-chan Event { return c.events }

// TimelineStreamEvents delivers decoded agent_stream payloads for the agents SubscribeTimelines
// named. An event without Item says only "read the timeline again".
func (c *Client) TimelineStreamEvents() <-chan TimelineStreamEvent { return c.streamEvents }

// TimelineStreamDropped signals that one or more stream events were dropped because the reader fell behind.
func (c *Client) TimelineStreamDropped() <-chan struct{} { return c.streamDropped }

// SubscribeTimelines asks the daemon to push agent_stream events for agentIDs' timelines, and
// returns the subscription (ReleaseSubscription ends it). With the client's selective timeline
// capability, the daemon pushes timelines only for agents named this way.
func (c *Client) SubscribeTimelines(ctx context.Context, agentIDs []string) (string, error) {
	ids := append([]string{}, agentIDs...)
	var out struct {
		SubscriptionID string `json:"subscriptionId"`
	}
	err := c.request(ctx, map[string]any{"type": "agent.timeline.set_subscription.request", "agentIds": ids}, &out)
	if err == nil && out.SubscriptionID == "" {
		err = errors.New("agent.timeline.set_subscription: no subscription id")
	}
	return out.SubscriptionID, err
}

// ReleaseSubscription ends a subscription.
func (c *Client) ReleaseSubscription(ctx context.Context, id string) error {
	var out json.RawMessage
	return c.request(ctx, map[string]any{"type": "subscription.release.request", "subscriptionId": id}, &out)
}

// Done closes when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err is why the connection ended, nil while it is open.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection.
func (c *Client) Close() error {
	c.fail(errors.New("closed"))
	return c.conn.Close(websocket.StatusNormalClosure, "")
}

func (c *Client) DaemonStatus(ctx context.Context) (DaemonStatus, error) {
	var s DaemonStatus
	err := c.request(ctx, map[string]any{"type": "daemon.get_status.request"}, &s)
	return s, err
}

const pageLimit = 200

type pageInfo struct {
	HasMore    bool   `json:"hasMore"`
	NextCursor string `json:"nextCursor"`
}

// Agents reads every unarchived agent and subscribes to their updates.
func (c *Client) Agents(ctx context.Context) ([]Agent, error) { return c.agents(ctx, false) }

// AgentsWithArchived reads every agent the daemon keeps, archived ones included, so a sub-agent
// that finished between two reads is not missed (a V2 run's agent sessions). The daemon lists
// archived agents only on a page whose own filter asks for them (filter.includeArchived), so
// every page asks. It opens no subscription: a subscription takes its request's filter, and one
// that included archived agents would push an archived agent as an update rather than a removal
// to whatever reads Events.
func (c *Client) AgentsWithArchived(ctx context.Context) ([]Agent, error) { return c.agents(ctx, true) }

func (c *Client) agents(ctx context.Context, archived bool) ([]Agent, error) {
	var out []Agent
	q := fetchQuery{typ: "fetch_agents_request", sortKey: "created_at", subscribe: !archived}
	if archived {
		q.filter = map[string]any{"includeArchived": true}
	}
	err := c.fetchAll(ctx, q, func(raw json.RawMessage) (pageInfo, error) {
		var p struct {
			Entries  []struct{ Agent Agent } `json:"entries"`
			PageInfo pageInfo                `json:"pageInfo"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return pageInfo{}, err
		}
		for _, e := range p.Entries {
			if archived || e.Agent.ArchivedAt.IsZero() {
				out = append(out, e.Agent)
			}
		}
		return p.PageInfo, nil
	})
	return out, err
}

// ErrLabelFilterIgnored is HasAgentLabelled's when the daemon listed an agent without the label asked
// for, so its answer says nothing of the agents that have it.
var ErrLabelFilterIgnored = errors.New("the Paseo daemon ignored the label filter")

// HasAgentLabelled reports whether the daemon keeps an agent, archived ones included, whose label
// key is exactly value. It asks for one agent on one page, however many the daemon keeps: the
// daemon filters before it cuts the list into pages (measured on Paseo 0.15.3, 0.18.2 and 0.22.4),
// so the first page has a match if there is any.
//
// False with no error is proof that there is none. The daemon drops a filter field it does not know
// without saying so, and a page can be cut short, so anything but a whole, empty and last page is an
// error. It opens no subscription, as AgentsWithArchived does not.
func (c *Client) HasAgentLabelled(ctx context.Context, key, value string) (bool, error) {
	const typ = "fetch_agents_request"
	// Pointers tell what the daemon left out from what it said is empty.
	var p struct {
		Entries  *[]struct{ Agent *Agent } `json:"entries"`
		PageInfo *struct {
			HasMore    *bool  `json:"hasMore"`
			NextCursor string `json:"nextCursor"`
			TotalCount int    `json:"totalCount"`
		} `json:"pageInfo"`
	}
	if err := c.request(ctx, map[string]any{"type": typ,
		"filter": map[string]any{"includeArchived": true, "labels": map[string]string{key: value}},
		"sort":   []any{map[string]any{"key": "created_at", "direction": "asc"}},
		"page":   map[string]any{"limit": 1}}, &p); err != nil {
		return false, err
	}
	if p.Entries == nil || p.PageInfo == nil || p.PageInfo.HasMore == nil {
		return false, fmt.Errorf("%s: the daemon sent part of a page", typ)
	}
	for _, e := range *p.Entries {
		if e.Agent == nil {
			return false, fmt.Errorf("%s: the daemon sent an entry with no agent", typ)
		}
		if got, ok := e.Agent.Labels[key]; ok && got == value {
			return true, nil
		}
	}
	if len(*p.Entries) > 0 {
		return false, fmt.Errorf("%s: %w", typ, ErrLabelFilterIgnored)
	}
	if *p.PageInfo.HasMore || p.PageInfo.NextCursor != "" || p.PageInfo.TotalCount != 0 {
		return false, fmt.Errorf("%s: the daemon sent an empty page of a list that is not", typ)
	}
	return false, nil
}

// Project is a registered project, whether or not it has a workspace.
type Project struct {
	ID        string `json:"projectId"`
	Name      string `json:"projectDisplayName"`
	Kind      string `json:"projectKind"`
	Directory string `json:"projectRootPath"`
}

// Projects reads the full registered project catalog, independent of workspaces.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	var out struct {
		Projects []Project `json:"projects"`
	}
	err := c.request(ctx, map[string]any{"type": "project.list.request"}, &out)
	return out.Projects, err
}

// AddProject registers cwd with the Paseo daemon so it appears in project.list.
func (c *Client) AddProject(ctx context.Context, cwd string) (Project, error) {
	var out struct {
		Project   *Project `json:"project"`
		Error     string   `json:"error"`
		ErrorCode string   `json:"errorCode"`
	}
	if err := c.request(ctx, map[string]any{"type": "project.add.request", "cwd": cwd}, &out); err != nil {
		return Project{}, err
	}
	if out.Error != "" {
		return Project{}, errors.New(out.Error)
	}
	if out.Project == nil {
		return Project{}, errors.New("project.add returned no project")
	}
	return *out.Project, nil
}

func (c *Client) Workspaces(ctx context.Context) ([]Workspace, error) {
	var out []Workspace
	err := c.fetchAll(ctx, fetchQuery{typ: "fetch_workspaces_request", sortKey: "name", subscribe: true}, func(raw json.RawMessage) (pageInfo, error) {
		var p struct {
			Entries  []Workspace `json:"entries"`
			PageInfo pageInfo    `json:"pageInfo"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return pageInfo{}, err
		}
		out = append(out, p.Entries...)
		return p.PageInfo, nil
	})
	return out, err
}

// fetchQuery is one paged read: its request type, its sort key (each fetch has its own keys:
// agents created_at, workspaces name), the filter every page sends (none when nil) and whether its
// first page subscribes to updates.
type fetchQuery struct {
	typ, sortKey string
	filter       map[string]any
	subscribe    bool
}

// fetchAll reads every page of q in sort key order. Every page sends q's filter, as the daemon
// filters each page by its own request; only the first page may open a subscription.
func (c *Client) fetchAll(ctx context.Context, q fetchQuery, page func(json.RawMessage) (pageInfo, error)) error {
	typ := q.typ
	cursor := ""
	for first := true; ; first = false {
		req := map[string]any{"type": typ, "sort": []any{map[string]any{"key": q.sortKey, "direction": "asc"}}}
		p := map[string]any{"limit": pageLimit}
		if cursor != "" {
			p["cursor"] = cursor
		}
		req["page"] = p
		if q.filter != nil {
			req["filter"] = q.filter
		}
		if first && q.subscribe {
			req["subscribe"] = map[string]any{}
		}
		var raw json.RawMessage
		if err := c.request(ctx, req, &raw); err != nil {
			return err
		}
		info, err := page(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", typ, err)
		}
		if !info.HasMore || info.NextCursor == "" {
			return nil
		}
		cursor = info.NextCursor
	}
}

// request sends msg as a session request and decodes its response payload into out.
func (c *Client) request(ctx context.Context, msg map[string]any, out any) error {
	id, _ := msg["requestId"].(string)
	if id == "" {
		id = "i" + strconv.FormatUint(c.nextID.Add(1), 10)
	}
	msg["requestId"] = id
	if err := ctx.Err(); err != nil {
		return notSent(fmt.Errorf("%s: %w", msg["type"], err))
	}
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return notSent(fmt.Errorf("paseo connection closed: %w", err))
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.write(ctx, map[string]any{"type": "session", "message": msg}); err != nil {
		return fmt.Errorf("%s: %w", msg["type"], err)
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return fmt.Errorf("%s: %w", msg["type"], r.err)
		}
		return json.Unmarshal(r.payload, out)
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", msg["type"], ctx.Err())
	case <-c.done:
		return fmt.Errorf("%s: paseo connection closed: %w", msg["type"], c.Err())
	}
}

// read dispatches the daemon's messages until the connection ends.
func (c *Client) read() {
	for {
		_, b, err := c.conn.Read(context.Background())
		if err != nil {
			c.fail(err)
			return
		}
		var m struct {
			Type    string `json:"type"`
			Message struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			} `json:"message"`
		}
		if json.Unmarshal(b, &m) != nil || m.Type != "session" {
			continue
		}
		var head struct {
			RequestID string `json:"requestId"`
			Error     string `json:"error"`
			Kind      string `json:"kind"`
		}
		_ = json.Unmarshal(m.Message.Payload, &head)
		switch m.Message.Type {
		case "agent_update", "workspace_update":
			if e, ok := decodeEvent(m.Message.Type, head.Kind, m.Message.Payload); ok {
				if n := c.updates.push(e); n > c.updates.max {
					c.fail(fmt.Errorf("update reader fell behind: %d agents and workspaces waiting", n))
					c.conn.CloseNow()
					return
				}
			}
		case "agent_stream":
			var p struct {
				AgentID   string    `json:"agentId"`
				Epoch     string    `json:"epoch"`
				Seq       int       `json:"seq"`
				Timestamp time.Time `json:"timestamp"`
				Event     struct {
					Type     string          `json:"type"`
					Provider string          `json:"provider"`
					TurnID   string          `json:"turnId"`
					Item     json.RawMessage `json:"item"`
				} `json:"event"`
			}
			if json.Unmarshal(m.Message.Payload, &p) == nil && p.AgentID != "" {
				ev := TimelineStreamEvent{
					AgentID:   p.AgentID,
					Epoch:     p.Epoch,
					Seq:       p.Seq,
					Timestamp: p.Timestamp,
					TurnID:    p.Event.TurnID,
					Provider:  p.Event.Provider,
				}
				if p.Event.Type == "timeline" && len(p.Event.Item) > 0 && json.Valid(p.Event.Item) {
					ev.Item = p.Event.Item
				}
				select {
				case c.streamEvents <- ev:
				default:
					select {
					case c.streamDropped <- struct{}{}:
					default:
					}
				}
			}
		case "rpc_error":
			c.answer(head.RequestID, reply{err: refused(errors.New(head.Error))})
		default:
			if head.RequestID != "" {
				c.answer(head.RequestID, reply{payload: m.Message.Payload})
			}
		}
	}
}

// deliver hands waiting updates to Events, oldest first, until the connection ends. One the reader
// leaves untaken for c.stall ends the connection.
func (c *Client) deliver() {
	stall := time.NewTimer(c.stall)
	stall.Stop()
	for {
		e, ok := c.updates.pop()
		if !ok {
			select {
			case <-c.updates.more:
				continue
			case <-c.done:
				return
			}
		}
		stall.Reset(c.stall)
		select {
		case c.events <- e:
			stall.Stop()
		case <-stall.C:
			c.fail(fmt.Errorf("update reader took no update in %s", c.stall))
			c.conn.CloseNow()
			return
		case <-c.done:
			stall.Stop()
			return
		}
	}
}

func decodeEvent(typ, kind string, payload json.RawMessage) (Event, bool) {
	var p struct {
		Agent     *Agent     `json:"agent"`
		AgentID   string     `json:"agentId"`
		Workspace *Workspace `json:"workspace"`
		ID        string     `json:"id"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return Event{}, false
	}
	switch {
	case typ == "agent_update" && kind == "upsert" && p.Agent != nil:
		if !p.Agent.ArchivedAt.IsZero() {
			return Event{AgentRemoved: p.Agent.ID}, true
		}
		return Event{Agent: p.Agent}, true
	case typ == "agent_update" && kind == "remove" && p.AgentID != "":
		return Event{AgentRemoved: p.AgentID}, true
	case typ == "workspace_update" && kind == "upsert" && p.Workspace != nil:
		return Event{Workspace: p.Workspace}, true
	case typ == "workspace_update" && kind == "remove" && p.ID != "":
		return Event{WorkspaceRemoved: p.ID}, true
	}
	return Event{}, false
}

func (c *Client) answer(id string, r reply) {
	c.mu.Lock()
	ch := c.pending[id]
	c.mu.Unlock()
	if ch != nil {
		select {
		case ch <- r:
		default:
		}
	}
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	close(c.done)
}

// writeTimeout bounds one write to the daemon. The daemon is on the same host: a write that has
// not gone out in this long means it stopped reading, and the connection is dropped.
const writeTimeout = 30 * time.Second

// write sends v on the connection. Waiting for the connection is bounded by ctx; the write itself
// only by writeTimeout, and a write that fails ends the connection.
func (c *Client) write(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	select {
	case c.writing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("paseo connection closed: %w", c.Err())
	}
	defer func() { <-c.writing }()
	if err := ctx.Err(); err != nil {
		return err // given up on while it waited: not sent
	}
	wctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.conn.Write(wctx, websocket.MessageText, b); err != nil {
		c.fail(fmt.Errorf("write: %w", err))
		c.conn.CloseNow()
		return err
	}
	return nil
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, b)
}
