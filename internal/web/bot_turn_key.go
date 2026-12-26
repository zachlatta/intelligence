package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Turn keys (README, Bots: Turn keys). All agents of a host share its key, and any of them can read every
// turn's id and agent with SQL, so neither says which bot calls. A turn's key does: the server derives it, sends
// it to the turn's host with the start, down the host's stream alone, and stores it nowhere.

func botTurnKey(signKey []byte, turn string) string {
	mac := hmac.New(sha256.New, signKey)
	_, _ = mac.Write([]byte("intelligence-bot-turn:" + turn))
	return hex.EncodeToString(mac.Sum(nil))
}

// botTurnKeyOf is the key of the turn that c starts, or "" when it starts none.
func botTurnKeyOf(signKey []byte, c fleet.Command) string {
	if c.Kind != hostclient.BotTurnStartKind {
		return ""
	}
	parsed, err := hostclient.ParseCommand(c.Kind, c.Args)
	a, ok := parsed.(hostclient.BotTurnStartArgs)
	if err != nil || !ok || a.Container != nil { // a container has its own run token
		return ""
	}
	return botTurnKey(signKey, a.TurnID)
}

// provenTurn reports whether r shows the key of bot turn id.
func (a *app) provenTurn(r *http.Request, id string) bool {
	given := r.Header.Get(workflow.BotTurnKeyHeader)
	return id != "" && given != "" && hmac.Equal([]byte(given), []byte(botTurnKey(a.embedSignKey, id)))
}
