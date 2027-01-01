// Package settings reads and writes the table settings: what somebody chose, and what there is one of. A row is an
// account's, or the whole server's (account_id NULL), under a scope and a key. Each kind of row has one type here,
// which says where its row is and what it may hold: a row is written only through it. SQL reads the table directly.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Server is the account of a row that is the whole server's. Every account reads those of the scopes provider and
// devbox (the table's policy own_rows).
const Server int64 = 0

// ProvidersOffSQL selects the key of each provider whose plan is off. It goes on with AND.
const ProvidersOffSQL = `SELECT key FROM settings WHERE account_id IS NULL AND scope = 'provider' AND value->>'enabled' = 'false'`

// Value is what one kind of row holds.
type Value interface {
	place() place
	// check says why the row may not hold this.
	check() error
}

type place struct {
	scope, key string
	server     bool // the whole server's, never an account's
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Get fills v, a pointer, from its row. With no row it says false and leaves v as it is.
func Get(ctx context.Context, q querier, account int64, v Value) (bool, error) {
	return get(ctx, q, account, v, "")
}

// Lock is Get, and keeps the row from every other writer until tx ends.
func Lock(ctx context.Context, tx pgx.Tx, account int64, v Value) (bool, error) {
	return get(ctx, tx, account, v, " FOR UPDATE")
}

func get(ctx context.Context, q querier, account int64, v Value, lock string) (bool, error) {
	where, args, err := row(account, v)
	if err != nil {
		return false, err
	}
	var value []byte
	err = q.QueryRow(ctx, "SELECT value FROM settings WHERE "+where+lock, args...).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(value, v)
}

// Put saves all of v. by is who chose it, empty for the server itself.
func Put(ctx context.Context, x execer, account int64, v Value, by string, at time.Time) error {
	_, err := insert(ctx, x, account, v, by, at, `DO UPDATE SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`)
	return err
}

// PutField saves one field of v, by its JSON name, and leaves the others of a row that is there as they are. A new
// row gets all of v.
func PutField(ctx context.Context, x execer, account int64, v Value, field, by string, at time.Time) error {
	_, err := insert(ctx, x, account, v, by, at, `DO UPDATE SET value = jsonb_set(s.value, ARRAY[$7::text], EXCLUDED.value->$7::text),
		updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`, field)
	return err
}

// PutChanged saves all of v unless the row already holds just that, so updated_at is when it last changed.
func PutChanged(ctx context.Context, x execer, account int64, v Value, by string, at time.Time) error {
	_, err := insert(ctx, x, account, v, by, at, `DO UPDATE SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
		WHERE s.value <> EXCLUDED.value`)
	return err
}

// Add saves v when its row is not there yet, and says whether it was not.
func Add(ctx context.Context, x execer, account int64, v Value, by string, at time.Time) (bool, error) {
	return insert(ctx, x, account, v, by, at, "DO NOTHING")
}

// Delete removes v's row, and says whether there was one.
func Delete(ctx context.Context, x execer, account int64, v Value) (bool, error) {
	where, args, err := row(account, v)
	if err != nil {
		return false, err
	}
	tag, err := x.Exec(ctx, "DELETE FROM settings WHERE "+where, args...)
	return tag.RowsAffected() > 0, err
}

func insert(ctx context.Context, x execer, account int64, v Value, by string, at time.Time, onConflict string, more ...any) (bool, error) {
	p := v.place()
	if p.server != (account == Server) {
		return false, misplaced(p, account)
	}
	if err := v.check(); err != nil {
		return false, fmt.Errorf("setting %s/%s: %w", p.scope, p.key, err)
	}
	value, err := json.Marshal(v)
	if err != nil {
		return false, err
	}
	tag, err := x.Exec(ctx, `INSERT INTO settings AS s (account_id, scope, key, value, updated_by, updated_at) VALUES (nullif($1::bigint, 0), $2, $3, $4, $5, $6)
		ON CONFLICT (account_id, scope, key) `+onConflict, append([]any{account, p.scope, p.key, value, by, at}, more...)...)
	return tag.RowsAffected() > 0, err
}

// row is the condition that finds v's row, and its arguments.
func row(account int64, v Value) (string, []any, error) {
	p := v.place()
	if p.server != (account == Server) {
		return "", nil, misplaced(p, account)
	}
	if p.server {
		return "account_id IS NULL AND scope = $1 AND key = $2", []any{p.scope, p.key}, nil
	}
	return "account_id = $3 AND scope = $1 AND key = $2", []any{p.scope, p.key, account}, nil
}

func misplaced(p place, account int64) error {
	if p.server {
		return fmt.Errorf("setting %s/%s is the server's, not account %d's", p.scope, p.key, account)
	}
	return fmt.Errorf("setting %s/%s is an account's, and none was named", p.scope, p.key)
}
