package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/promptcache"
)

// Routing a workflow run's agents through the gateway on a V1 host (gateway mode, HOST_GATEWAY_URL).
//
// The host client gives the agents it starts itself (a run's project and orchestrator agents) the
// gateway relay's env, but the sub-agents an orchestrator starts with `paseo run` go straight to the
// Paseo daemon and never pass through it, and they do most of a run's work. Every Paseo agent does
// pass through this wrapper, though (a provider's command in Paseo's config), with its workspace in
// PASEO_WORKSPACE_ID. So the host client keeps a note of the workspaces that hold a run's agents and
// of the relay's env (RunAgents, in RunAgentsPath), and the wrapper points an agent in one of them at
// the relay (RouteRunAgent) for the providers the host's gateway token allows. Every other Paseo
// agent, such as the ones Zach or a schedule starts, and a run's agy, go through the host's client
// gateway token when `intelligence client install` set one up (ClientRoute), as the interactive
// CLIs do; on a host without one they keep the host's own logins.

// RunAgents is the host client's note to the provider wrapper. It holds no secret: the relay
// adds the host's gateway token, and the env holds only its address and placeholder.
type RunAgents struct {
	// UpdatedAt is when the host client last wrote it; past RunAgentsMaxAge it is not followed.
	UpdatedAt time.Time `json:"updatedAt"`
	// Workspaces are the Paseo workspaces that hold a workflow run's agents.
	Workspaces []string `json:"workspaces"`
	// BotWorkspaces maps a Paseo bot workspace's id to the UUID its relay route is kept under (as
	// BotRouteEnv), so the wrapper routes its agents through the relay's /bot/<id>/... prefix for
	// turn-level attribution.
	BotWorkspaces map[string]string `json:"botWorkspaces,omitempty"`
	// Env is gateway mode's agent env (hostclient.GatewayAgentEnv); empty when gateway mode, or
	// pointing new agents at it, is off.
	Env map[string]string `json:"env,omitempty"`
	// Relay is the relay's loopback address, host:port.
	Relay string `json:"relay,omitempty"`
	// Providers are those the host's gateway token allows on the gateway's routes.
	Providers []string `json:"providers,omitempty"`
	// BotProviders are those the relay takes on a bot's routes, whose tokens are the bot turn's own:
	// Providers and antigravity. Empty from a host client that predates it.
	BotProviders []string `json:"botProviders,omitempty"`
}

// BotRouteEnv is set in a bot turn's agent (hostclient) to the UUID its relay route is kept under,
// so its first agent is routed before the note lists its new workspace in BotWorkspaces.
const BotRouteEnv = "INTELLIGENCE_BOT_ROUTE"

// RunAgentsMaxAge is how old a note may be and still be followed: the host client rewrites it every
// few seconds, so an older one means it is not running, and neither is the relay.
const RunAgentsMaxAge = 2 * time.Minute

// RelayTokenEnv holds the relay's placeholder for Codex's gateway provider (its env_key): Codex
// sends it as its bearer, and the relay replaces it with the host's gateway token.
const RelayTokenEnv = "INTELLIGENCE_GATEWAY_RELAY_TOKEN"

// RunAgentsPath is where the host client writes the note for home's user.
func RunAgentsPath(home string) string {
	return filepath.Join(home, ".config", "intelligence", "run-agents.json")
}

// WriteRunAgents replaces the note at path at once (0600, its directory made 0700 if missing).
func WriteRunAgents(path string, ra RunAgents) error {
	data, err := json.Marshal(ra)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".run-agents-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp, 0o600)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ReadRunAgents reads the note at path; a missing one is an empty note (route nothing).
func ReadRunAgents(path string) (RunAgents, error) {
	var ra RunAgents
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ra, nil
	}
	if err != nil {
		return ra, err
	}
	if err := json.Unmarshal(data, &ra); err != nil {
		return RunAgents{}, fmt.Errorf("%s: %w", path, err)
	}
	return ra, nil
}

// DialRelay checks that the relay at addr takes connections.
func DialRelay(addr string) error {
	c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return err
	}
	return c.Close()
}

// RouteRunAgent is env and args for a provider CLI (args[0]) started in a workflow run's workspace
// in gateway mode: ra's env over env, with no other credential (OverrideEnv) left to override it,
// and for Codex, when the host token allows codex, the gateway's /openai route as its model
// provider. Claude run workers default to an hour's prompt cache unless their launch names a
// lifetime (promptcache). Anything else, an agent bound to a leased broker login
// (INTELLIGENCE_CREDENTIALS_DIR) included, is returned unchanged. When the agent would be routed but
// the note is stale or the relay does not answer, it is also unchanged, so it runs on the host's own
// login, and note says why.
func RouteRunAgent(env, args []string, ra RunAgents, now time.Time, dial func(addr string) error) (outEnv, outArgs []string, note string) {
	outEnv, outArgs, note, _ = routeRunAgent(env, args, ra, now, dial)
	return outEnv, outArgs, note
}

// relayRoute is how far the relay takes a run's agent.
type relayRoute int

const (
	relayNone     relayRoute = iota // not a run's agent, gateway mode off, or the relay is gone
	relayTunnel                     // the relay's env, but the CLI stays on the host's own login
	relayProvider                   // the relay's env and the gateway's route for the CLI's provider
)

// relayProviderOf is the gateway provider a CLI reaches through the relay's routes, "" for one
// the relay only tunnels. agy is never one: a host token that allows antigravity has the gateway's
// CONNECT port intercept TLS for Google's hosts, which no agent on the relay trusts, so a run's agy
// goes through the client gateway instead (ClientRoute), and a bot's does too but for its model
// calls (routeBotAgy).
func relayProviderOf(binary string) string {
	switch binary {
	case "claude", "codex":
		return binary
	}
	return ""
}

// relayAllows says whether the note's host token allows provider; a note with no providers is from
// a host client that only ever allowed claude.
func relayAllows(ra RunAgents, provider string) bool {
	if len(ra.Providers) == 0 {
		return provider == "claude"
	}
	return slices.Contains(ra.Providers, provider)
}

var botRouteRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// botRoute is the UUID env's agent is kept under on the relay's bot routes, "" for no bot's: the one
// its own env names (BotRouteEnv), else, for an agent a bot's agent started, its workspace's.
func botRoute(env []string, ra RunAgents) string {
	if id := envValue(env, BotRouteEnv); botRouteRe.MatchString(id) {
		return id
	}
	return ra.BotWorkspaces[envValue(env, "PASEO_WORKSPACE_ID")]
}

// routeBotAgy is a client-gateway-routed env (ClientRoute's) with agy's Cloud Code calls sent to the
// relay's route for its bot instead, where they get the turn's own token. What agy reaches outside
// CLOUD_CODE_URL (its profile, its remote config: no model calls) stays on the client gateway's
// CONNECT port and token: a tunnel is kept open across turns, and a turn's token ends with it.
func routeBotAgy(env []string, relay, botID string) []string {
	out := slices.Clone(env)
	for i, kv := range out {
		if strings.HasPrefix(kv, "CLOUD_CODE_URL=") {
			out[i] = "CLOUD_CODE_URL=http://" + relay + "/bot/" + botID + "/google"
		}
	}
	return out
}

func routeRunAgent(env, args []string, ra RunAgents, now time.Time, dial func(addr string) error) (outEnv, outArgs []string, note string, how relayRoute) {
	ws := envValue(env, "PASEO_WORKSPACE_ID")
	botID := botRoute(env, ra)
	if (botID == "" && (ws == "" || !slices.Contains(ra.Workspaces, ws))) || envValue(env, "INTELLIGENCE_CREDENTIALS_DIR") != "" || len(ra.Env) == 0 || len(args) == 0 {
		return env, args, "", relayNone
	}
	if now.Sub(ra.UpdatedAt) > RunAgentsMaxAge {
		return env, args, fmt.Sprintf("the host client's run-agents note is stale (written %s): is `intelligence host` running? Starting on this host's own login",
			ra.UpdatedAt.Format(time.RFC3339)), relayNone
	}
	if err := dial(ra.Relay); err != nil {
		return env, args, fmt.Sprintf("the gateway relay on %s does not answer (%v): starting on this host's own login", ra.Relay, err), relayNone
	}
	add := maps.Clone(ra.Env)
	prefix := ""
	if botID != "" {
		prefix = "/bot/" + botID
		if add["ANTHROPIC_BASE_URL"] != "" {
			add["ANTHROPIC_BASE_URL"] = "http://" + ra.Relay + prefix + "/anthropic"
		}
	}
	outArgs = args
	how = relayTunnel
	switch p := relayProviderOf(filepath.Base(args[0])); {
	case p == "codex" && relayAllows(ra, p):
		outArgs = CodexGatewayArgs(args, "http://"+ra.Relay+prefix+"/openai/backend-api/codex", RelayTokenEnv)
		add[RelayTokenEnv] = paseo.GatewayRelayPlaceholder
		how = relayProvider
	case p == "claude" && relayAllows(ra, p):
		how = relayProvider
		ttl := promptcache.Long
		if botID != "" {
			ttl = promptcache.Short // A bot's warm session sets its own lifetime.
		}
		env = promptcache.Default(env, ttl)
	}
	return GatewayEnv(env, add), outArgs, "", how
}

// ClientRoute points a Paseo agent at the gateway with the host's client gateway token
// (clientgw.AgentRoute, the same route `intelligence client exec` gives an interactive CLI). routed
// false leaves env and args as they were, with note saying why when the client gateway is set up
// but cannot take the agent; a host with no client gateway declines silently. A routed agent's note
// is something to report about its start.
type ClientRoute func(env, args []string) (outEnv, outArgs []string, note string, routed bool)

// CodexGatewayArgs is Codex's args (args[0] the binary) with the gateway's /openai route at base as
// its model provider, ahead of its own arguments so every subcommand takes it, and the token in
// the variable envKey names.
func CodexGatewayArgs(args []string, base, envKey string) []string {
	return append([]string{args[0],
		"-c", `model_providers.intelligence={name="Intelligence gateway",base_url="` + base + `",wire_api="responses",env_key="` + envKey + `"}`,
		"-c", `model_provider="intelligence"`}, args[1:]...)
}

// burstAgent selects the short cache for bot workers and Paseo schedules. Run workers
// keep the client gateway's hour by default, just as they do on the relay.
func burstAgent(env []string, ra RunAgents) bool {
	ws := envValue(env, "PASEO_WORKSPACE_ID")
	return ws != "" && (ra.BotWorkspaces[ws] != "" || !slices.Contains(ra.Workspaces, ws) && scheduleWorkspace(env, ws))
}

// scheduleWorkspace says whether ws is the workspace of a Paseo schedule's run. Nothing in the
// agent's env says so, but Paseo records the workspace in the schedule's file
// ($PASEO_HOME/schedules/<id>.json) before it starts the agent. A file it cannot read counts as no.
func scheduleWorkspace(env []string, ws string) bool {
	home := envValue(env, "PASEO_HOME")
	if home == "" {
		home = filepath.Join(envValue(env, "HOME"), ".paseo")
	}
	files, _ := filepath.Glob(filepath.Join(home, "schedules", "*.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil || !bytes.Contains(data, []byte(ws)) {
			continue
		}
		var s struct {
			Runs []struct {
				WorkspaceID string `json:"workspaceId"`
			} `json:"runs"`
		}
		if json.Unmarshal(data, &s) != nil {
			continue
		}
		for _, run := range s.Runs {
			if run.WorkspaceID == ws {
				return true
			}
		}
	}
	return false
}

// GatewayEnv is env with add laid over it (add's keys sorted, after env's) and every other
// credential variable (OverrideEnv) dropped, so none overrides the gateway's.
func GatewayEnv(env []string, add map[string]string) []string {
	out := make([]string, 0, len(env)+len(add))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := add[k]; ok || slices.Contains(OverrideEnv, k) {
			continue
		}
		out = append(out, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(add)) {
		out = append(out, k+"="+add[k])
	}
	return out
}
