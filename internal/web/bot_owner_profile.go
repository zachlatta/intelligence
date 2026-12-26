package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// About you (README, Bots: About you): what every bot knows about the owner. Outside a turn only the
// owner's browser session writes it, as its text reaches every bot. In a turn, the primary bot does,
// on the owner's own words, and other bots pass on what the owner told them (bot/owner_profile.go).

func (a *app) ownerProfileRoutes(mux *http.ServeMux) {
	for _, path := range []string{"/api/bots/profile", "/api/bots/owner-rules"} { // the second is its first name
		mux.HandleFunc("GET "+path, a.botOwnerRulesGet)
		mux.HandleFunc("PUT "+path, a.ownerOnly(bot.ActionBotOwnerRulesEdit, a.putBotOwnerRules))
	}
	mux.HandleFunc("POST /api/bots/profile/revert", a.ownerOnly(bot.ActionBotOwnerRulesEdit, a.revertBotOwnerRules))
	mux.HandleFunc("GET /api/bot-turns/{id}/owner-profile", a.hostRead(a.botTurnBound(a.botTurnProfileGet)))
	mux.HandleFunc("POST /api/bot-turns/{id}/owner-profile", a.hostWrite(a.botTurnBound(a.botTurnProfilePost)))
}

// botOwnerRulesRequest is PUT /api/bots/profile.
type botOwnerRulesRequest struct {
	Content      string `json:"content"`
	ExpectSHA256 string `json:"expectSha256,omitempty"`
}

// botOwnerProfileRevertRequest is POST /api/bots/profile/revert: andLater undoes every update after
// revision too, rather than it alone.
type botOwnerProfileRevertRequest struct {
	Revision int  `json:"revision"`
	AndLater bool `json:"andLater,omitempty"`
}

// botProfileOp is a turn's POST /api/bot-turns/{id}/owner-profile: op get, append (text, reason), write
// (content, expectSha256, reason), note (text, ownerMessage?) or dismiss (notes).
type botProfileOp struct {
	Op              string  `json:"op"`
	Text            string  `json:"text"`
	Content         string  `json:"content"`
	ExpectSHA256    string  `json:"expectSha256"`
	Reason          string  `json:"reason"`
	EvidenceMessage int64   `json:"evidenceMessage"`
	Notes           []int64 `json:"notes"`
	OwnerMessage    int64   `json:"ownerMessage"`
}

// botOwnerRulesGet: GET /api/bots/profile: 200 About you, for the owner's browser session, any agent
// approval token of scope all, or a host key.
func (a *app) botOwnerRulesGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	answer := func(account int64) {
		about, err := a.bots.GetOwnerRules(r.Context(), account)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, about)
	}
	raw, ok := bearerOf(r)
	switch {
	case !ok:
		a.read(func(v viewer) http.HandlerFunc {
			return func(http.ResponseWriter, *http.Request) { answer(v.acct.ID) }
		})(w, r)
	case strings.HasPrefix(raw, workflow.AgentTokenPrefix):
		if t, actor, ok := a.profileToken(w, r, raw, bot.ActionBotOwnerRulesRead); ok {
			if err := bot.TokenScopeAllows(t.Scope); err != nil {
				botAnswer(w, a.bots.RecordTokenRefusal(r.Context(), t.Account, actor, bot.ActionBotOwnerRulesRead, "", err))
				return
			}
			answer(t.Account)
		}
	default:
		if acct, _, ok := a.hostCaller(w, r); ok {
			answer(acct.ID)
		}
	}
}

// profileToken is the live agent approval token raw and its actor; it answers when raw is none, or when
// its use for action does not say who makes it (tokenActor).
func (a *app) profileToken(w http.ResponseWriter, r *http.Request, raw, action string) (workflow.AgentToken, bot.Actor, bool) {
	t, err := a.wf.AgentTokenByToken(r.Context(), raw)
	if errors.Is(err, workflow.ErrAgentTokenInvalid) {
		workflowMessage(w, http.StatusUnauthorized, err.Error())
		return t, bot.Actor{}, false
	}
	if err != nil {
		botAnswer(w, err)
		return t, bot.Actor{}, false
	}
	signedInAs(r, t.Account)
	actor, ok := a.tokenActor(w, r, t, action)
	return t, actor, ok
}

// ownerOnly serves h to the owner's browser session alone. Whoever sends a token or key (an agent
// approval token whatever its actions, a host's, an MCP token) gets 403, and an agent token's attempt
// is recorded as action.
func (a *app) ownerOnly(action string, h botHandler) http.HandlerFunc {
	owner := a.write(a.botOwner(h))
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := bearerOf(r)
		if !ok {
			owner(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		refusal := &bot.Error{Status: http.StatusForbidden, Msg: "only the account's owner edits About you here, signed in to /bots: no token or key does"}
		if !strings.HasPrefix(raw, workflow.AgentTokenPrefix) {
			botAnswer(w, refusal)
			return
		}
		if t, actor, ok := a.profileToken(w, r, raw, action); ok {
			botAnswer(w, a.bots.RecordTokenRefusal(r.Context(), t.Account, actor, action, "", refusal))
		}
	}
}

// putBotOwnerRules: PUT /api/bots/profile {"content", "expectSha256"?}: 200 About you as saved.
func (a *app) putBotOwnerRules(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botOwnerRulesRequest
		if !decodeBot(w, r, &req) {
			return
		}
		about, err := a.bots.PutOwnerRules(r.Context(), account, actor, req.Content, req.ExpectSHA256)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, about)
	}
}

// revertBotOwnerRules: POST /api/bots/profile/revert {"revision", "andLater"?}: 200 About you without
// that update; 409 when later ones changed the same lines, or nothing of it is left.
func (a *app) revertBotOwnerRules(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botOwnerProfileRevertRequest
		if !decodeBot(w, r, &req) {
			return
		}
		about, err := a.bots.RevertOwnerRules(r.Context(), account, actor, req.Revision, req.AndLater)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, about)
	}
}

// botTurnProfileGet: GET /api/bot-turns/{id}/owner-profile: 200 About you, for any bot in its turn.
func (a *app) botTurnProfileGet(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		about, err := a.bots.TurnProfile(r.Context(), turnCaller(r, acct, host))
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, about)
	}
}

func turnCaller(r *http.Request, acct accounts.Account, host string) bot.TurnCaller {
	return bot.TurnCaller{Account: acct.ID, Host: host, Turn: r.PathValue("id"), Agent: r.Header.Get(workflow.AgentHeader)}
}

// botTurnProfilePost: POST /api/bot-turns/{id}/owner-profile (botProfileOp). get answers as the GET
// does. append, write and dismiss are the primary bot's, and note every other bot's: 200 About you
// (with "changed"), {"dismissed"} or 201 the note. A change that does not rest on the owner's own words is 403.
func (a *app) botTurnProfilePost(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var op botProfileOp
		if !decodeBot(w, r, &op) {
			return
		}
		c := turnCaller(r, acct, host)
		code := http.StatusOK
		var out any
		var err error
		switch op.Op {
		case "get":
			out, err = a.bots.TurnProfile(r.Context(), c)
		case "append", "write":
			out, err = a.bots.EditProfile(r.Context(), c, bot.ProfileEdit{Append: op.Text, Content: op.Content, Expect: op.ExpectSHA256,
				Replace: op.Op == "write", Reason: op.Reason, EvidenceMessage: op.EvidenceMessage, Notes: op.Notes})
		case "note":
			code = http.StatusCreated
			out, err = a.bots.AddProfileNote(r.Context(), c, op.Text, op.OwnerMessage)
		case "dismiss":
			out, err = map[string]any{"dismissed": op.Notes}, a.bots.DismissProfileNotes(r.Context(), c, op.Notes)
		default:
			err = &bot.Error{Status: http.StatusBadRequest, Msg: "op is get, append, write, note or dismiss"}
		}
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, code, out)
	}
}
