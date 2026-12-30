package paseo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// ImportAgent is a provider's session, with its files in the provider's own place, to go on with as a new agent.
type ImportAgent struct {
	WorkspaceID string
	Cwd         string // the directory the session ran in
	Provider    string
	SessionID   string // the provider's own id for it (NativeSessionID)
	Labels      map[string]string
}

// SessionHandle is how Paseo is asked for provider's session id: Antigravity's is a plugin's, which has an envelope of its own.
func SessionHandle(provider, id string) string {
	if provider == "antigravity" {
		return fmt.Sprintf(`%s{"version":1,"data":{"sessionId":%q}}`, pluginSessionPrefix, id)
	}
	return id
}

// ImportAgent makes an agent of a session, which starts no turn. The agent has the session's history, and the
// provider's default mode, whatever mode the session ran in: SetAgentMode, SetAgentModel and SetAgentThinking set
// them. Claude is not asked for the session before the first message: one it does not have imports as an agent
// with no history.
func (c *Client) ImportAgent(ctx context.Context, a ImportAgent) (Agent, error) {
	labels := a.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	var p struct {
		Agent *Agent `json:"agent"`
	}
	if err := c.command(ctx, map[string]any{"type": "import_agent_request", "providerId": a.Provider, "providerHandleId": SessionHandle(a.Provider, a.SessionID),
		"cwd": a.Cwd, "workspaceId": a.WorkspaceID, "labels": labels}, &p); err != nil {
		return Agent{}, err
	}
	if p.Agent == nil {
		return Agent{}, errors.New("import_agent: the daemon returned no agent")
	}
	return *p.Agent, nil
}

func (c *Client) SetAgentModel(ctx context.Context, id, model string) error {
	return c.command(ctx, map[string]any{"type": "set_agent_model_request", "agentId": id, "modelId": model}, nil)
}

func (c *Client) SetAgentThinking(ctx context.Context, id, option string) error {
	return c.command(ctx, map[string]any{"type": "set_agent_thinking_request", "agentId": id, "thinkingOptionId": option}, nil)
}

func (c *Client) SetAgentMode(ctx context.Context, id, mode string) error {
	return c.command(ctx, map[string]any{"type": "set_agent_mode_request", "agentId": id, "modeId": mode}, nil)
}

// End is the cursor at the end of t: a read after it has only what comes later. Nil for an empty timeline.
func (t Timeline) End() *Cursor {
	if len(t.Entries) == 0 {
		return nil
	}
	return &Cursor{Epoch: t.Epoch, Seq: t.Entries[len(t.Entries)-1].SeqEnd}
}

// HasMessage reports whether t has a message to the agent.
func (t Timeline) HasMessage() bool {
	for _, e := range t.Entries {
		var it struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(e.Item, &it) == nil && it.Type == "user_message" {
			return true
		}
	}
	return false
}
