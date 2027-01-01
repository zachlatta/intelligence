package audit

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// ActionGrantUse is a use of an agent approval token, or a refused try (GrantUse).
const ActionGrantUse = "grant.use"

// GrantUse is one use of an agent approval token or a bot's session, allowed or refused.
type GrantUse struct {
	At         time.Time
	Account    int64
	TokenID    string // agent_approval_tokens.id
	Permission string // the token action used or refused (launch, approve, bot_update...): one of Intelligence's own names
	AgentID    string // the name the agent gave itself
	Refusal    Words  // why it was refused (ReasonOf; 500 bytes are kept); empty: it was allowed

	// What it touched, each empty when it touched none.
	RunID, RequestID, BotID, WorkflowID string
	TurnID                              string // the bot turn that acted, for a bot's session

	// IdempotencyKey is the Idempotency-Key that came with it, of which audit has the SHA-256. An allowed use takes the
	// key once for its token and permission (UseKey); RequestHash, what it asked for, refuses the key for something else.
	IdempotencyKey, RequestHash string
}

// UseKey is the Entry.DedupeKey of an allowed GrantUse with an Idempotency-Key.
func UseKey(tokenID, permission, idempotencyKey string) string {
	return tokenID + ":" + permission + ":" + keyHash(idempotencyKey)
}

// keyHash stands for an Idempotency-Key, which its caller made up: any text.
func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// RecordUse records u. A second allowed use with its idempotency key is a unique violation of OnceIndex.
func RecordUse(ctx context.Context, q Execer, u GrantUse) error {
	if u.Permission == "" {
		return errors.New("audit: the use of a token needs its permission")
	}
	e := Entry{
		CreatedAt: u.At, AccountID: &u.Account, Action: ActionGrantUse, GrantID: u.TokenID, Permission: u.Permission,
		Actor:      Actor{Kind: ActorAgentToken, ID: u.TokenID, AgentID: u.AgentID},
		ObjectType: "agent_token", ObjectID: u.TokenID,
		RunID: u.RunID, BotID: u.BotID, TurnID: u.TurnID, RequestID: u.RequestID,
		Summary: map[string]any{},
	}
	if u.TurnID != "" {
		e.Actor.Kind, e.Actor.ID = ActorBotTurn, u.TurnID
	}
	switch {
	case u.RunID != "":
		e.ObjectType, e.ObjectID = "workflow_run", u.RunID
	case u.RequestID != "":
		e.ObjectType, e.ObjectID = "workflow_proposal", u.RequestID
	case u.BotID != "":
		e.ObjectType, e.ObjectID = "bot", u.BotID
	case u.WorkflowID != "":
		e.ObjectType, e.ObjectID = "workflow", u.WorkflowID
	}
	if u.Refusal != "" {
		e.Result, u.Refusal = ResultRefused, u.Refusal[:min(len(u.Refusal), 500)]
	} else if u.IdempotencyKey != "" {
		e.DedupeKey = UseKey(u.TokenID, u.Permission, u.IdempotencyKey)
	}
	if u.IdempotencyKey != "" {
		u.IdempotencyKey = keyHash(u.IdempotencyKey)
	}
	for key, value := range map[string]string{"workflow_id": u.WorkflowID, "refusal": string(u.Refusal), "idempotency_key": u.IdempotencyKey, "request_hash": u.RequestHash} {
		if value != "" {
			e.Summary[key] = value
		}
	}
	return insert(ctx, q, e)
}

// SecretEvent is something done with a credential: by name and id, never a value.
type SecretEvent struct {
	At                                time.Time // zero: now
	Account                           int64
	Kind                              string // mint, fetch, revoke, expose or deny
	RunID, RootID, DerivedID          string // the run, its root credential and the one made from it
	Host, ContainerID, Name, Delivery string // the credential's host, where it went, its name and how it was delivered
	Detail                            string // in the program's own words
}

// RecordSecret records e, by the actor attached to ctx. Host is the credential's, not always the caller's: without an
// actor a revocation is the program's own sweep, and anything else the host's.
func RecordSecret(ctx context.Context, q Execer, e SecretEvent) error {
	e.RunID, e.RootID, e.DerivedID = strings.ToLower(e.RunID), strings.ToLower(e.RootID), strings.ToLower(e.DerivedID) // as Postgres writes them
	out := Entry{
		CreatedAt: e.At, AccountID: &e.Account, Action: "secret." + e.Kind, ObjectType: "secret", ObjectID: e.Name, RunID: e.RunID, Host: e.Host,
		Client: Caller(ctx), Summary: map[string]any{},
	}
	if e.Name == "" {
		out.ObjectType, out.ObjectID = "credential", cmp.Or(e.DerivedID, e.RootID)
	}
	if e.Kind == "deny" {
		out.Result = ResultRefused
	}
	actor, known := attached(ctx)
	switch {
	case known:
		out.Actor = Actor{Kind: actor.Kind, ID: actor.ID}
	case e.Kind == "revoke" && strings.HasPrefix(e.Detail, "gateway token:"):
		out.Actor.Kind = ActorUnknown
	case e.Kind == "revoke", e.Host == "":
		out.Actor.Kind = ActorServer
	default:
		out.Actor = Actor{Kind: ActorHostKey, ID: e.Host}
	}
	for key, value := range map[string]string{"delivery": e.Delivery, "detail": e.Detail,
		"run_credential_id": e.RootID, "derived_credential_id": e.DerivedID, "container_id": e.ContainerID} {
		if value != "" {
			out.Summary[key] = value
		}
	}
	return insert(ctx, q, out)
}

// RequestEvent is what became of a proposal: it was approved, rejected, withdrawn, edited, undone or reopened. Why it was
// rejected or withdrawn is on the proposal itself, where it can be hidden.
type RequestEvent struct {
	At       time.Time
	Account  int64
	ID, Kind string
	Actor    string // who did it, as the proposal's page names them
	Revision int    // the one it was done to, 0 when it is not said

	// An agent or bot that acted on the owner's behalf: the name it gave itself, its token, its bot and its turn.
	OnBehalfOf                      bool
	AgentID, TokenID, BotID, TurnID string
}

// RecordRequest records e, with the caller attached to ctx.
func RecordRequest(ctx context.Context, q Execer, e RequestEvent) error {
	out := Entry{
		CreatedAt: e.At, AccountID: &e.Account, Action: "request.decided", ObjectType: "workflow_proposal", ObjectID: e.ID, RequestID: e.ID,
		Actor: Actor{AgentID: e.AgentID}, Client: Caller(ctx), GrantID: e.TokenID, BotID: e.BotID, TurnID: e.TurnID,
		Summary: map[string]any{"on_behalf_of": e.OnBehalfOf},
	}
	switch e.Kind {
	case "edited", "undone", "reopened":
		out.Action = "request." + e.Kind
	default:
		out.Summary["decision"] = e.Kind
	}
	if e.Actor != "" {
		out.Summary["actor"] = e.Actor
	}
	if e.Revision != 0 {
		out.Summary["revision"] = e.Revision
	}
	kind, name, labeled := strings.Cut(e.Actor, ":")
	switch {
	case e.TurnID != "":
		out.Actor.Kind, out.Actor.ID = ActorBotTurn, e.TurnID
	case e.TokenID != "":
		out.Actor.Kind, out.Actor.ID = ActorAgentToken, e.TokenID
	case labeled && kind == "mcp":
		out.Actor.Kind, out.Actor.ID = ActorMCP, name
	case labeled && kind == "host":
		out.Actor.Kind, out.Actor.ID = ActorHostKey, name
	case labeled && kind == "account":
		out.Actor.Kind, out.Actor.ID = ActorBrowser, name
	case e.Actor != "":
		out.Actor.Kind, out.Actor.ID = ActorBrowser, e.Actor
	default:
		out.Actor.Kind = ActorServer
	}
	return insert(ctx, q, out)
}

// ActionPasswordTry is a decision tried on a card in another app or a chat, which may ask for the account's password (CardTry).
const ActionPasswordTry = "request.password_try"

// CardTry is one decision tried on the card of a sign-off, a question or a token request, by the actor attached to the
// context.
type CardTry struct {
	At             time.Time
	Account        int64
	RunID, TokenID string // whose card: one of them
	Decision       string // approve, deny or reply
	Outcome        string // approved, denied, replied, bad_password, locked or refused
	Detail         Words  // why it was refused (ReasonOf)
	AskEventID     int64  // the ask it answered, 0 when it is not known
}

// RecordTry leaves the card's via in client: data.via counts decisions, and this is a try.
func RecordTry(ctx context.Context, q Execer, t CardTry) error {
	actor := ActorFrom(ctx)
	e := Entry{CreatedAt: t.At, AccountID: &t.Account, Action: ActionPasswordTry, ObjectType: "agent_token", ObjectID: t.TokenID, GrantID: t.TokenID,
		Actor: Actor{Kind: actor.Kind, ID: actor.ID}, Client: Caller(ctx),
		Summary: map[string]any{"decision": t.Decision, "outcome": t.Outcome}}
	if t.RunID != "" {
		e.ObjectType, e.ObjectID, e.RunID = "workflow_run", t.RunID, t.RunID
	}
	switch t.Outcome {
	case "approved", "denied", "replied":
	default:
		e.Result = ResultRefused
	}
	if t.Detail != "" {
		e.Summary["detail"] = string(t.Detail)
	}
	if t.AskEventID != 0 {
		e.Summary["ask_event_id"] = t.AskEventID
	}
	return insert(ctx, q, e)
}
