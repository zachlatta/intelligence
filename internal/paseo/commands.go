package paseo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// The requests below change the daemon: they create, rename and archive workspaces and agents, and
// send agents messages. Each fails with the daemon's own reason when it refuses.

// CreateWorkspace is a workspace to create. IdempotencyKey makes a repeat of the same creation
// (a command delivered twice) return the first workspace instead of making a second.
type CreateWorkspace struct {
	Cwd            string // the directory, or for a worktree the repository it is cut from
	Worktree       bool   // a new git worktree on a new Branch, instead of the directory itself
	Branch         string // the worktree's new branch; "" lets the daemon name it
	Base           string // the ref the branch starts from; "" is the repository's default
	WorktreeSlug   string // the worktree's managed directory slug (<=50 chars); "" lets the daemon derive it from Branch
	Title          string
	IdempotencyKey string
}

// ErrWorkspaceCreationKeyConflict means the daemon already has a different request for this key.
var ErrWorkspaceCreationKeyConflict = errors.New("workspace_request_key_conflict")

func (c *Client) CreateWorkspace(ctx context.Context, w CreateWorkspace) (Workspace, error) {
	if w.Cwd == "" {
		return Workspace{}, errors.New("create workspace: no directory")
	}
	src := map[string]any{"kind": "directory", "path": w.Cwd}
	if w.Worktree {
		src = map[string]any{"kind": "worktree", "cwd": w.Cwd, "action": "branch-off"}
		if w.Branch != "" {
			src["branchName"] = w.Branch
		}
		if w.Base != "" {
			src["baseBranch"] = w.Base
		}
		if w.WorktreeSlug != "" {
			src["worktreeSlug"] = w.WorktreeSlug
		}
	}
	req := map[string]any{"type": "workspace.create.request", "source": src}
	if w.Title != "" {
		req["title"] = w.Title
	}
	if w.IdempotencyKey != "" {
		req["idempotencyKey"] = w.IdempotencyKey
	}
	var p struct {
		Workspace *Workspace `json:"workspace"`
	}
	if err := c.command(ctx, req, &p); err != nil {
		if err.Error() == "workspace.create.request: "+ErrWorkspaceCreationKeyConflict.Error() {
			return Workspace{}, fmt.Errorf("workspace.create.request: %w", ErrWorkspaceCreationKeyConflict)
		}
		return Workspace{}, err
	}
	if p.Workspace == nil {
		return Workspace{}, errors.New("workspace.create: the daemon returned no workspace")
	}
	return *p.Workspace, nil
}

func (c *Client) WorkspaceCreation(ctx context.Context, key string) (Workspace, error) {
	var p struct {
		Snapshot *struct {
			Phase     string     `json:"phase"`
			Workspace *Workspace `json:"workspace"`
		} `json:"snapshot"`
	}
	req := map[string]any{"type": "creation.subscribe.request", "kind": "workspace", "idempotencyKey": key, "subscribe": false}
	if err := c.command(ctx, req, &p); err != nil {
		return Workspace{}, err
	}
	if p.Snapshot == nil || p.Snapshot.Phase != "completed" || p.Snapshot.Workspace == nil {
		return Workspace{}, ErrWorkspaceCreationKeyConflict
	}
	return *p.Snapshot.Workspace, nil
}

// CreateAgent is an agent to start. IdempotencyKey makes a repeat return the first agent.
type CreateAgent struct {
	WorkspaceID string // the workspace it runs in; "" lets the daemon pick or make one for Cwd
	Cwd         string // its working directory, in the workspace
	Provider    string // claude, codex, ...
	Model       string
	Thinking    string // thinking option id
	Mode        string // provider mode id (permissions)
	ServiceTier string // codex speed: the service_tier feature value (priority, ultrafast); "" is the default
	Title       string
	Prompt      string // the first message, sent once it starts
	Labels      map[string]string
	// Env is the agent's own environment (agent.create.request's env), which Paseo keeps as its
	// launchEnv, in plain text on disk, and replays on every resume: pointers only (a credential
	// directory, a login's name), never a token. CheckEnv refuses one that looks like a secret.
	Env map[string]string
	// DisallowedTools are tools the agent never gets, sent as the provider launch option
	// providerOptions.disallowedTools (Claude's): they bind wherever the agent runs.
	DisallowedTools []string

	IdempotencyKey string
}

// secretEnvKeys are variables that carry a credential themselves: never set through Paseo.
var secretEnvKeys = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_REFRESH_TOKEN",
	"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY"}

// GatewayRelayPlaceholder is the ANTHROPIC_AUTH_TOKEN a host in gateway mode gives its agents
// (hostclient.GatewayAgentEnv): not a secret, it only makes Claude Code send a bearer, which the
// host's loopback relay replaces with its gateway token. CheckEnv lets it through.
const GatewayRelayPlaceholder = "intelligence-gateway-relay"

// tokenPrefixes start the providers' tokens and keys: Anthropic and OpenAI keys and OAuth tokens
// (sk-, sk-ant-), JWTs (eyJ, OpenAI's access and id tokens), Google access tokens (ya29.).
var tokenPrefixes = []string{"sk-", "eyJ", "ya29."}

// CheckEnv refuses an agent environment that would put a credential in Paseo's launchEnv: a key
// that is a credential variable, or a value that looks like a token. The error never quotes it.
func CheckEnv(env map[string]string) error {
	for k, v := range env {
		if slices.Contains(secretEnvKeys, strings.ToUpper(k)) && !gatewayRelayCredential(env, k, v) {
			return fmt.Errorf("agent env %s would carry a credential: Paseo keeps env on disk", k)
		}
		for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == '=' || r == ':' || r == ',' || r == '"' }) {
			for _, p := range tokenPrefixes {
				if strings.HasPrefix(f, p) && len(f) > len(p) {
					return fmt.Errorf("agent env %s looks like a token: Paseo keeps env on disk, so it takes pointers only", k)
				}
			}
		}
	}
	return nil
}

// gatewayRelayCredential reports whether k=v is the gateway relay's placeholder credential: the
// exact GatewayRelayPlaceholder as ANTHROPIC_AUTH_TOKEN, beside an ANTHROPIC_BASE_URL that is the
// relay's /anthropic route on a loopback address and port, as hostclient.GatewayAgentEnv sets it
// (or a bot's /bot/<botID>/anthropic route, as a bot turn's agent gets it).
func gatewayRelayCredential(env map[string]string, k, v string) bool {
	if !strings.EqualFold(k, "ANTHROPIC_AUTH_TOKEN") || v != GatewayRelayPlaceholder {
		return false
	}
	found := false
	for bk, base := range env {
		if !strings.EqualFold(bk, "ANTHROPIC_BASE_URL") {
			continue
		}
		if !gatewayRelayBaseURL(base) {
			return false
		}
		found = true
	}
	return found
}

// gatewayRelayBaseURL reports whether base is http://<loopback address>:<port>/anthropic, or
// the relay's route for one bot, http://<loopback address>:<port>/bot/<botID>/anthropic, with
// botID a lower-case UUID as the relay takes it (gatewayrelay's botPathRe).
func gatewayRelayBaseURL(base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.User != nil || !gatewayRelayPath(u.Path) || u.RawPath != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	ap, err := netip.ParseAddrPort(u.Host)
	return err == nil && ap.Addr().IsLoopback() && ap.Port() != 0
}

var relayBotPathRe = regexp.MustCompile(`^/bot/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/anthropic$`)

// gatewayRelayPath reports whether p is the relay's /anthropic route, plain or a bot's.
func gatewayRelayPath(p string) bool {
	return p == "/anthropic" || relayBotPathRe.MatchString(p)
}

func (c *Client) CreateAgent(ctx context.Context, a CreateAgent) (Agent, error) {
	if a.Cwd == "" || a.Provider == "" {
		return Agent{}, notSent(errors.New("create agent: a directory and a provider are needed"))
	}
	if err := CheckEnv(a.Env); err != nil {
		return Agent{}, notSent(err)
	}
	cfg := map[string]any{"provider": a.Provider, "cwd": a.Cwd}
	for k, v := range map[string]string{"model": a.Model, "thinkingOptionId": a.Thinking, "modeId": a.Mode, "title": a.Title} {
		if v != "" {
			cfg[k] = v
		}
	}
	if a.ServiceTier != "" {
		// set at creation, Paseo keeps it in the agent's config and sends it with every turn
		cfg["featureValues"] = map[string]any{"service_tier": a.ServiceTier}
	}
	if len(a.DisallowedTools) > 0 {
		cfg["providerOptions"] = map[string]any{"disallowedTools": a.DisallowedTools}
	}
	labels := a.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	req := map[string]any{"type": "agent.create.request", "config": cfg, "labels": labels}
	if a.WorkspaceID != "" {
		req["workspaceId"] = a.WorkspaceID
	}
	if a.Prompt != "" {
		req["initialPrompt"] = a.Prompt
	}
	if a.IdempotencyKey != "" {
		req["idempotencyKey"] = a.IdempotencyKey
	}
	if len(a.Env) > 0 {
		req["env"] = a.Env
	}
	var p struct {
		Agent *Agent `json:"agent"`
	}
	if err := c.command(ctx, req, &p); err != nil {
		return Agent{}, err
	}
	if p.Agent == nil {
		return Agent{}, errors.New("agent.create: the daemon returned no agent")
	}
	return *p.Agent, nil
}

// ArchiveWorkspace archives a workspace (and, for a Paseo worktree, removes it).
func (c *Client) ArchiveWorkspace(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "archive_workspace_request", "workspaceId": id}, nil)
}

func (c *Client) ArchiveAgent(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "archive_agent_request", "agentId": id}, nil)
}

// RefreshAgent loads the same persisted agent, unarchiving it if needed. Modern
// clients must explicitly recover the owning workspace first. It does not start a turn.
func (c *Client) RefreshAgent(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "refresh_agent_request", "agentId": id}, nil)
}

// InspectAgent includes archived persistence records, unlike Agents' live subscription.
func (c *Client) InspectAgent(ctx context.Context, id string) (*Agent, error) {
	var p struct {
		Agent *Agent `json:"agent"`
	}
	err := c.command(ctx, map[string]any{"type": "fetch_agent_request", "agentId": id}, &p)
	return p.Agent, err
}

// WorkspaceRecovery is the daemon's durable recovery plan, without workspace secrets.
type WorkspaceRecovery struct {
	Kind    string `json:"kind"`
	Action  string `json:"action"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func (c *Client) InspectWorkspaceRecovery(ctx context.Context, id string) (WorkspaceRecovery, error) {
	var p struct {
		State WorkspaceRecovery `json:"state"`
	}
	err := c.command(ctx, map[string]any{"type": "workspace.recovery.inspect.request", "workspaceId": id}, &p)
	return p.State, err
}

// RestoreWorkspace recreates an archived worktree and unarchives its workspace.
func (c *Client) RestoreWorkspace(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "workspace.recovery.restore.request", "workspaceId": id}, nil)
}

// SetWorkspaceTitle renames a workspace; "" goes back to the name the daemon derives.
func (c *Client) SetWorkspaceTitle(ctx context.Context, id, title string) error {
	var t any = title
	if title == "" {
		t = nil
	}
	return c.command(ctx, map[string]any{"type": "workspace.title.set.request", "workspaceId": id, "title": t}, nil)
}

func (c *Client) RenameAgent(ctx context.Context, id, title string) error {
	return c.command(ctx, map[string]any{"type": "update_agent_request", "agentId": id, "name": title}, nil)
}

// SetAgentLabels sets labels on an agent; the daemon merges them into its others.
func (c *Client) SetAgentLabels(ctx context.Context, id string, labels map[string]string) error {
	return c.command(ctx, map[string]any{"type": "update_agent_request", "agentId": id, "labels": labels}, nil)
}

// How a message treats a turn the agent is running: Steer joins it (the daemon falls back to
// interrupting when the provider cannot steer), Interrupt stops it and starts a new one. Either
// starts a turn on an agent that is not running.
const (
	Steer     = "steer"
	Interrupt = "interrupt"
)

// SendMessage sends an agent a message. messageID makes a repeat of the same message a no-op.
// turn is Steer, Interrupt or "" (the daemon's default, which interrupts).
func (c *Client) SendMessage(ctx context.Context, agentID, text, messageID, turn string) error {
	req := map[string]any{"type": "send_agent_message_request", "agentId": agentID, "text": text}
	if messageID != "" {
		req["messageId"] = messageID
	}
	switch turn {
	case "":
	case Steer, Interrupt:
		req["activeTurnBehavior"] = turn
	default:
		return notSent(fmt.Errorf("send message: unknown turn behavior %q", turn))
	}
	return c.command(ctx, req, nil)
}

func (c *Client) CancelAgent(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "cancel_agent_request", "agentId": id}, nil)
}

// command is a request whose answer says in its payload whether the daemon did it: a non-empty
// error, or accepted or ok false, is a refusal.
func (c *Client) command(ctx context.Context, msg map[string]any, out any) error {
	typ := fmt.Sprint(msg["type"])
	var raw json.RawMessage
	if err := c.request(ctx, msg, &raw); err != nil {
		return err
	}
	var p struct {
		Error    *string `json:"error"`
		Accepted *bool   `json:"accepted"`
		OK       *bool   `json:"ok"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("%s: %w", typ, err)
	}
	switch {
	case p.Error != nil && *p.Error != "":
		return refused(fmt.Errorf("%s: %s", typ, *p.Error))
	case p.Accepted != nil && !*p.Accepted, p.OK != nil && !*p.OK:
		return refused(fmt.Errorf("%s: refused by the daemon", typ))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
