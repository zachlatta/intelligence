// Package audit records append-only, secret-free audit events in audit_events.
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
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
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
	// ActorUnknown is a Caller nobody kept, as audit_log names one: never an audit_events row's kind.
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
	AgentID    string // the name the agent using a token gave itself (internal/caller), kept in the summary
	SessionID  string // non-secret sessions.id UUID for browser sessions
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

// Caller is the actor attached to ctx as JSON, for the caller column of the trails that audit_log
// reads beside audit_events (who acted, from which session, device and address). It is nil when
// no actor is attached: the server acted, or the trail's own columns say who.
func Caller(ctx context.Context) any {
	a, ok := ctx.Value(actorContextKey{}).(Actor)
	if !ok || a.Kind == "" {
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

// Entry is one append-only row to insert into audit_events.
type Entry struct {
	CreatedAt     time.Time
	AccountID     *int64
	Actor         Actor
	Action        string
	ObjectType    string
	ObjectID      string
	Result        string
	Summary       map[string]any
	DeletedCounts map[string]int64
}

// RecordTx inserts e into audit_events inside tx. If the insert fails, the caller must abort tx
// so no unaudited state change commits.
func RecordTx(ctx context.Context, tx pgx.Tx, e Entry) error {
	return insert(ctx, tx, e)
}

// Record inserts e into audit_events directly on db (used for refused attempts that perform no
// mutating transaction).
func Record(ctx context.Context, db *pgxpool.Pool, e Entry) error {
	return insert(ctx, db, e)
}

func insert(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, e Entry) error {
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
	if actor.AgentID != "" {
		e.Summary = maps.Clone(e.Summary)
		if e.Summary == nil {
			e.Summary = map[string]any{}
		}
		e.Summary["agent_id"] = actor.AgentID
	}
	summary := SanitizeSummary(e.Summary)
	if actor.Via != "" {
		if summary == nil {
			summary = map[string]any{}
		}
		summary["via"] = actor.Via
		if actor.MCPTokenID != "" {
			summary["mcp_token_id"] = actor.MCPTokenID
		}
		if actor.SessionID != "" {
			summary["session_id"] = actor.SessionID
		}
	}
	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("audit: marshal summary: %w", err)
	}
	counts := e.DeletedCounts
	if counts == nil {
		counts = map[string]int64{}
	}
	countsJSON, err := json.Marshal(counts)
	if err != nil {
		return fmt.Errorf("audit: marshal deleted_counts: %w", err)
	}
	var sessionID *string
	if actor.SessionID != "" {
		s := actor.SessionID
		sessionID = &s
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO audit_events
		(created_at, account_id, actor_kind, actor_id, action, object_type, object_id, result, summary, deleted_counts, session_id, device, client_addr)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb, $11::uuid, $12, $13)
		RETURNING id`,
		at, e.AccountID, actor.Kind, clean(actor.ID), e.Action, e.ObjectType, clean(e.ObjectID), result,
		string(summaryJSON), string(countsJSON), sessionID, clean(actor.Device), actor.ClientAddr).Scan(&id)
	if err != nil {
		return fmt.Errorf("audit: insert %s: %w", e.Action, err)
	}
	return nil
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
