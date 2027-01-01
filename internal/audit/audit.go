// Package audit records who did, or was refused, what in the append-only table audit, without secrets.
//
// State-changing operations call RecordTx inside the same database transaction as the change
// itself so that a change that cannot be audited is rolled back. Refused attempts are recorded
// through RecordRefusal under a burst/rate limiter so repeated failures cannot fill the table.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ActorKind identifies how a caller acted.
const (
	ActorBrowser    = "browser"
	ActorAgentToken = "agent_token"
	ActorBotTurn    = "bot_turn"
	ActorHostKey    = "host_key"
	ActorMCP        = "mcp"
	ActorAPIKey     = "api_key"
	ActorServer     = "server"
	ActorAnonymous  = "anonymous"
	// ActorUnknown is a Caller nobody kept.
	ActorUnknown = "unknown"
)

// Result is whether the action succeeded or was refused.
const (
	ResultDone    = "done"
	ResultRefused = "refused"
)

// BotGroup records the proposal IDs shown together and the revisions selected.
type BotGroup struct {
	Members  []string       `json:"members"`
	Selected map[string]int `json:"selected"`
}

// Actor describes who performed an action and where they came from.
type Actor struct {
	BotGroup   *BotGroup
	Kind       string
	ID         string
	AgentID    string // the name the agent using a token gave itself (internal/caller)
	SessionID  string // non-secret credentials.id UUID of a browser session
	Device     string // plain-English browser/device description (e.g. "Chrome on Mac")
	ClientAddr string // normalized client IP address
	MCPTokenID string
	Via        string // where in the app a decision was made (ViaBotsChat), when that is recorded
}

// ViaBotsChat is Actor.Via of a decision made with a card's own buttons in Bots chat.
const ViaBotsChat = "bots_chat"

type actorContextKey struct{}

// WithActor attaches actor metadata to ctx so downstream transactional store methods
// automatically record who initiated the change.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFrom returns the actor attached to ctx, or a server actor when none was attached.
func ActorFrom(ctx context.Context) Actor {
	if ctx != nil {
		if a, ok := ctx.Value(actorContextKey{}).(Actor); ok && a.Kind != "" {
			return a
		}
	}
	return Actor{Kind: ActorServer}
}

// attached is the actor attached to ctx, if one is.
func attached(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorContextKey{}).(Actor)
	return a, ok && a.Kind != ""
}

// Caller is the actor attached to ctx as JSON, for Entry.Client and for the caller column of the
// trails that audit_log reads beside audit (who acted, from which session, device and address). It is
// nil when no actor is attached: the server acted, or the trail's own columns say who.
func Caller(ctx context.Context) any {
	a, ok := attached(ctx)
	if !ok {
		return nil
	}
	b, err := json.Marshal(struct {
		BotGroup   *BotGroup `json:"bot_group,omitempty"`
		Kind       string    `json:"kind"`
		ID         string    `json:"id,omitempty"`
		SessionID  string    `json:"session_id,omitempty"`
		Device     string    `json:"device,omitempty"`
		ClientAddr string    `json:"client_addr,omitempty"`
		MCPTokenID string    `json:"mcp_token_id,omitempty"`
		Via        string    `json:"via,omitempty"`
	}{a.BotGroup, a.Kind, clean(a.ID), a.SessionID, clean(a.Device), a.ClientAddr, a.MCPTokenID, a.Via})
	if err != nil {
		return nil
	}
	return string(b)
}

// clean makes an identifier fit to store: no credential, at most 512 bytes.
func clean(s string) string { return sanitizeString(s) }

// AccountID returns a pointer to id for Entry.AccountID.
func AccountID(id int64) *int64 {
	return &id
}

// Entry is one append-only row of audit.
type Entry struct {
	CreatedAt     time.Time // zero: now
	AccountID     *int64
	Actor         Actor // zero: the one attached to the context
	Action        string
	ObjectType    string
	ObjectID      string
	Result        string // empty: ResultDone
	Summary       map[string]any
	DeletedCounts map[string]int64

	// What else the act touched, by id, each left out when it is empty.
	GrantID, Permission             string // the token or grant that allowed it, and for what
	DedupeKey                       string // once ever for the account and action: a second is a unique violation of OnceIndex
	RunID, BotID, TurnID, RequestID string
	Host                            string
	Client                          any // nil: the actor's session, device and address; else a Caller
}

// OnceIndex is the unique index that refuses a second Entry with one DedupeKey.
const OnceIndex = "audit_once"

type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// RecordTx inserts e into audit inside tx. If the insert fails, the caller must abort tx
// so no unaudited state change commits.
func RecordTx(ctx context.Context, tx pgx.Tx, e Entry) error {
	return insert(ctx, tx, e)
}

// Record inserts e into audit directly on db (used for refused attempts that perform no
// mutating transaction).
func Record(ctx context.Context, db *pgxpool.Pool, e Entry) error {
	return insert(ctx, db, e)
}

func insert(ctx context.Context, q Execer, e Entry) error {
	if e.Action == "" {
		return errors.New("audit: action is required")
	}
	if e.ObjectType == "" {
		return errors.New("audit: object_type is required")
	}
	actor := e.Actor
	if actor.Kind == "" {
		actor = ActorFrom(ctx)
	}
	result := e.Result
	if result == "" {
		result = ResultDone
	}
	at := e.CreatedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	data := SanitizeSummary(e.Summary)
	if actor.Via != "" {
		data["via"] = actor.Via
		if actor.MCPTokenID != "" {
			data["mcp_token_id"] = actor.MCPTokenID
		}
		if actor.SessionID != "" {
			data["session_id"] = actor.SessionID
		}
	}
	if len(e.DeletedCounts) > 0 {
		data["deleted_counts"] = e.DeletedCounts
	}
	dataJSON, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("audit: marshal %s: %w", e.Action, err)
	}
	client := e.Client
	if client == nil {
		client = actor.client()
	}
	var account any
	if e.AccountID != nil {
		account = *e.AccountID
	}

	// Only the columns that hold something are named: the secret broker's role may write just a few.
	var columns, places []string
	var values []any
	for _, c := range []struct {
		name  string
		value any
	}{
		{"at", at}, {"account_id", account}, {"action", e.Action}, {"result", result},
		{"actor_kind", actor.Kind}, {"actor_id", clean(actor.ID)}, {"agent_id", clean(actor.AgentID)}, {"client", client},
		{"grant_id", e.GrantID}, {"permission", clean(e.Permission)}, {"dedupe_key", e.DedupeKey},
		{"object_kind", e.ObjectType}, {"object_id", clean(e.ObjectID)},
		{"run_id", e.RunID}, {"bot_id", e.BotID}, {"turn_id", e.TurnID}, {"request_id", e.RequestID}, {"host", e.Host},
		{"data", string(dataJSON)},
	} {
		if c.value != nil && c.value != "" {
			columns, values = append(columns, c.name), append(values, c.value)
			places = append(places, "$"+strconv.Itoa(len(values)))
		}
	}
	if _, err := q.Exec(ctx, "INSERT INTO audit ("+strings.Join(columns, ", ")+") VALUES ("+strings.Join(places, ", ")+")", values...); err != nil {
		return fmt.Errorf("audit: insert %s: %w", e.Action, err)
	}
	return nil
}

// client is from where a acted, as JSON, or nil when nothing of it is known.
func (a Actor) client() any {
	if a.SessionID == "" && a.Device == "" && a.ClientAddr == "" {
		return nil
	}
	b, err := json.Marshal(struct {
		SessionID  string `json:"session_id,omitempty"`
		Device     string `json:"device,omitempty"`
		ClientAddr string `json:"client_addr,omitempty"`
	}{a.SessionID, clean(a.Device), a.ClientAddr})
	if err != nil {
		return nil
	}
	return string(b)
}

// ChangedFields names the JSON fields that differ between before and after, sorted, leaving out
// ignore. Only the names: a field's value may hold a prompt or a secret.
func ChangedFields(before, after any, ignore ...string) []string {
	was, is := jsonFields(before), jsonFields(after)
	changed := []string{}
	for field, v := range is {
		if string(was[field]) != string(v) {
			changed = append(changed, field)
		}
	}
	for field := range was {
		if _, ok := is[field]; !ok {
			changed = append(changed, field)
		}
	}
	changed = slices.DeleteFunc(changed, func(f string) bool { return slices.Contains(ignore, f) })
	slices.Sort(changed)
	return changed
}

func jsonFields(v any) map[string]json.RawMessage {
	fields := map[string]json.RawMessage{}
	if raw, err := json.Marshal(v); err == nil {
		_ = json.Unmarshal(raw, &fields)
	}
	return fields
}

// PruneTx runs the server's own cleanup action in tx: deletes maps each table to a DELETE that
// takes args and returns the account_id of every row it deleted. Each account whose rows went gets
// one record of how many, and rows of no account one of their own. It returns how many went.
func PruneTx(ctx context.Context, tx pgx.Tx, action string, summary map[string]any, deletes map[string]string, args ...any) (int64, error) {
	var total int64
	none := map[string]int64{}
	counts := map[int64]map[string]int64{}
	for table, del := range deletes {
		rows, err := tx.Query(ctx, `WITH gone (account_id) AS (`+del+`) SELECT account_id, count(*) FROM gone GROUP BY account_id`, args...)
		if err != nil {
			return 0, fmt.Errorf("prune %s: %w", table, err)
		}
		var account *int64
		var n int64
		if _, err := pgx.ForEachRow(rows, []any{&account, &n}, func() error {
			total += n
			if account == nil {
				none[table] = n
				return nil
			}
			if counts[*account] == nil {
				counts[*account] = map[string]int64{}
			}
			counts[*account][table] = n
			return nil
		}); err != nil {
			return 0, fmt.Errorf("prune %s: %w", table, err)
		}
	}
	record := func(account *int64, deleted map[string]int64) error {
		return RecordTx(ctx, tx, Entry{
			AccountID: account, Actor: Actor{Kind: ActorServer}, Action: action,
			ObjectType: "server_cleanup", ObjectID: strings.TrimPrefix(action, "server_cleanup."), Summary: summary, DeletedCounts: deleted,
		})
	}
	for account, deleted := range counts {
		if err := record(AccountID(account), deleted); err != nil {
			return 0, err
		}
	}
	if len(none) > 0 {
		if err := record(nil, none); err != nil {
			return 0, err
		}
	}
	return total, nil
}
