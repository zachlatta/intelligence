package audit_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// An allowed use takes its idempotency key once, whoever is first to commit; a refused one leaves it free.
func TestAUsesKeyIsTakenOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	insertTestAccount(t, d, 1, "alice")
	const token = "50000000-0000-4000-8000-000000000001"
	use := audit.GrantUse{At: time.Now(), Account: 1, TokenID: token, Permission: "launch", IdempotencyKey: "k", RequestHash: "ab12"}
	taken := func(err error) bool {
		var pg *pgconn.PgError
		return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == audit.OnceIndex
	}
	refused := use
	refused.Refusal = "no such workflow in this account"
	for range 2 {
		if err := audit.RecordUse(ctx, d.Owner, refused); err != nil {
			t.Fatal(err)
		}
	}

	// The second waits for the first, and has the key when that one is undone.
	for _, commit := range []bool{false, true} {
		first, err := d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := audit.RecordUse(ctx, first, use); err != nil {
			t.Fatal(err)
		}
		second := make(chan error, 1)
		go func() {
			tx, err := d.Owner.Begin(ctx)
			if err == nil {
				err = errors.Join(audit.RecordUse(ctx, tx, use), tx.Rollback(ctx))
			}
			second <- err
		}()
		select {
		case err := <-second:
			t.Fatalf("the second did not wait: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		if commit {
			err = first.Commit(ctx)
		} else {
			err = first.Rollback(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := <-second; taken(err) != commit || !commit && err != nil {
			t.Errorf("after the first was committed %v, the second: %v", commit, err)
		}
	}
	other := use
	other.Permission = "create"
	if err := audit.RecordUse(ctx, d.Owner, other); err != nil {
		t.Errorf("the key of a launch is taken for a create: %v", err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(concat_ws(' ', permission, result, object_kind, data), E'\n' ORDER BY id) FROM audit`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	const key = `"idempotency_key": "8254c329a92850f6d539dd376f4816ee2764517da5e0235514af433164480d7a"}` // SHA-256 of k: its caller may write anything in it
	if want := strings.Repeat(`launch refused agent_token {"refusal": "no such workflow in this account", "request_hash": "ab12", `+key+"\n", 2) +
		`launch done agent_token {"request_hash": "ab12", ` + key + "\n" + `create done agent_token {"request_hash": "ab12", ` + key; got != want {
		t.Errorf("audit has\n%s\nwant\n%s", got, want)
	}

	// A use says for what, in one of Intelligence's names: a row without it would break the pages that list it for good.
	for _, permission := range []string{"", "the password is hunter2"} {
		other.Permission, other.IdempotencyKey = permission, ""
		if err := audit.RecordUse(ctx, d.Owner, other); err == nil {
			t.Errorf("a use with the permission %q is recorded", permission)
		}
	}
}
