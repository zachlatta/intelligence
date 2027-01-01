// Package caller is the one rule for the name an agent gives itself when it uses or asks for an agent
// approval token (README, Agent approval tokens: Who used it): runs, workflows, proposals and bots all
// check it here. A name is the caller's own word. It says who did a thing, and never allows one.
package caller

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/audit"
)

const (
	// Header carries the name. A Paseo agent's is its id alone; other kinds have a prefix, and no Paseo
	// id has a colon.
	Header = "X-Paseo-Agent-Id"
	// UserAgent is what the CLI sends since it names itself. Before, it sent Go's own (oldCLIAgent).
	UserAgent   = "intelligence-cli"
	oldCLIAgent = "Go-http-client/"

	// MaxLen is the longest name.
	MaxLen = 200

	claudeSession = "claude-session:"
	codexSession  = "codex-session:"
	bot           = "bot:"
)

// OldCLIsUntil ends the time in which a CLI from before this rule may use a token and name nobody. A
// host updates its CLI from the server within seconds of a deploy (README, Self-update); the days are
// for hosts that are away. Until then such a use is recorded with no name, as before.
var OldCLIsUntil = time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)

var nameRe = regexp.MustCompile(`^(claude-session:|codex-session:)?[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Clean is name when it is a well-formed one, else "". A bot's is not: only the server gives a bot's
// name (to the bot's own session), so no caller passes as one.
func Clean(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > MaxLen || !nameRe.MatchString(name) {
		return ""
	}
	return name
}

// IsSession reports whether name is a coding session outside Paseo, which no host reports: the server
// has no record of whose it is.
func IsSession(name string) bool {
	name = strings.TrimSpace(name)
	return strings.HasPrefix(name, claudeSession) || strings.HasPrefix(name, codexSession)
}

// FromEnv is the name of the agent a command runs in, or "": its Paseo agent, else its Claude Code or
// Codex session. When one of those two runs inside the other both are set, and nothing says which is
// the inner one: Claude Code's is taken.
func FromEnv(getenv func(string) string) string {
	for _, v := range []struct{ env, prefix string }{
		{"PASEO_AGENT_ID", ""}, {"CLAUDE_CODE_SESSION_ID", claudeSession}, {"CODEX_THREAD_ID", codexSession},
	} {
		if id := strings.TrimSpace(getenv(v.env)); id != "" {
			return v.prefix + id
		}
	}
	return ""
}

const how = "nothing was done. Say who you are: the intelligence CLI takes it from PASEO_AGENT_ID, CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID; " +
	"a direct HTTP call sends the header " + Header + " with a Paseo agent id, " + claudeSession + "<session id> or " + codexSession + "<thread id>"

var (
	errNobody error = audit.Words("this use of an agent approval token does not say who makes it, so " + how)
	errBad    error = audit.Words("the name given with this agent approval token is not one Intelligence takes, so " + how)
)

type oldCLIKey struct{}

// WithUserAgent marks ctx when userAgent is that of a CLI from before this rule.
func WithUserAgent(ctx context.Context, userAgent string) context.Context {
	return context.WithValue(ctx, oldCLIKey{}, strings.HasPrefix(userAgent, oldCLIAgent))
}

// ForUse is the name to record for a token's use at now, or why the use is refused: name is missing or
// not one Clean takes. A CLI from before this rule may still leave it out until OldCLIsUntil.
func ForUse(ctx context.Context, name string, now time.Time) (string, error) {
	if strings.TrimSpace(name) == "" {
		if old, _ := ctx.Value(oldCLIKey{}).(bool); old && now.Before(OldCLIsUntil) {
			return "", nil
		}
		return "", errNobody
	}
	clean := Clean(name)
	if clean == "" {
		return "", errBad
	}
	return clean, nil
}

// Words says a recorded name in plain words, as a sentence starts. A use from before names were asked
// for has none.
func Words(name string) string {
	for _, k := range []struct{ prefix, words string }{
		{claudeSession, "Claude Code session "}, {codexSession, "Codex session "},
	} {
		if id, ok := strings.CutPrefix(name, k.prefix); ok {
			return k.words + short(id)
		}
	}
	if slug, ok := strings.CutPrefix(name, bot); ok {
		return "Bot " + slug
	}
	if name == "" {
		return "Not recorded"
	}
	return "Paseo agent " + short(name)
}

func short(id string) string { return id[:min(len(id), 12)] }
