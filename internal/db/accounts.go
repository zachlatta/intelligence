package db

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AccountPoolCache lets tests (internal/dbtest) reuse warm per-slot account-role pools across
// tests on the same database slot. In production this is unset and every AccountRoles owns
// and closes its own pools.
type AccountPoolCache interface {
	Get(readonly *pgxpool.Pool, role string) (*pgxpool.Pool, bool)
	Put(readonly *pgxpool.Pool, role string, pool *pgxpool.Pool) bool
}

var accountPoolCache atomic.Pointer[AccountPoolCache]

// SetAccountPoolCache installs (or clears, when nil) the process-wide test pool cache.
func SetAccountPoolCache(c AccountPoolCache) {
	if c == nil {
		accountPoolCache.Store(nil)
		return
	}
	accountPoolCache.Store(&c)
}

// AccountRoles gives each account its own login role, through which it reads only its own rows
// (row-level security keys on the role: current_account_id()). A role is named after the read-only
// role and the account ("<readonly>_a<id>"), is a member of the read-only role (so it can SELECT
// what that role can), and is read-only by default. Its password is derived from the read-only
// role's, which only the server knows, so every server instance derives the same one, and Ensure
// sets it again after the read-only password changes.
type AccountRoles struct {
	owner, readonly *pgxpool.Pool

	mu     sync.Mutex
	pools  map[string]*pgxpool.Pool
	cached map[string]bool
}

// accountPoolConns bounds each account's read pool.
const accountPoolConns = 4

// NewAccountRoles makes account roles with owner (a role that can create roles) and connects them
// as readonly does, to the same database.
func NewAccountRoles(owner, readonly *pgxpool.Pool) *AccountRoles {
	return &AccountRoles{owner: owner, readonly: readonly, pools: map[string]*pgxpool.Pool{}}
}

func (a *AccountRoles) RoleName(id int64) (string, error) {
	name := a.readonly.Config().ConnConfig.User + "_a" + strconv.FormatInt(id, 10)
	if len(name) > 63 {
		return "", fmt.Errorf("account role %q is longer than Postgres allows: use a shorter read-only role name", name)
	}
	return name, nil
}

func (a *AccountRoles) password(role string) string {
	m := hmac.New(sha256.New, []byte(a.readonly.Config().ConnConfig.Password))
	m.Write([]byte("intelligence account role\x00" + role))
	return hex.EncodeToString(m.Sum(nil))
}

type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Ensure creates role, or brings it up to date: its password, its settings, its membership.
// Within a transaction it is undone with it. It leaves the role's attributes and password alone
// when they are already right and it can tell (it can read pg_authid): rewriting a role's
// pg_authid row, a catalog every database shares, clears every cached plan on the cluster.
func (a *AccountRoles) Ensure(ctx context.Context, q Querier, role string) error {
	ro := a.readonly.Config().ConnConfig.User
	if role == "" || ro == "" {
		return errors.New("account role: no name")
	}
	var exists bool
	if err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", role).Scan(&exists); err != nil {
		return err
	}
	verb := "ALTER"
	if !exists {
		verb = "CREATE"
	}
	var set string
	if err := q.QueryRow(ctx, "SELECT format('"+verb+" ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT NOBYPASSRLS NOREPLICATION PASSWORD %L', $1::text, $2::text)",
		role, a.password(role)).Scan(&set); err != nil {
		return err
	}
	r := pgx.Identifier{role}.Sanitize()
	stmts := []string{
		set,
		// Setting a role's setting to the value it has, or granting a membership it has, changes
		// nothing that clears plans.
		"ALTER ROLE " + r + " SET default_transaction_read_only = on",
		"ALTER ROLE " + r + " SET statement_timeout = '10s'",
		"GRANT " + pgx.Identifier{ro}.Sanitize() + " TO " + r,
	}
	if exists {
		current, err := a.roleIsCurrent(ctx, q, role)
		if err != nil {
			return err
		}
		if current {
			stmts = stmts[1:]
		}
	}
	for _, s := range stmts {
		if _, err := q.Exec(ctx, s); err != nil {
			return fmt.Errorf("account role %s: %w", role, err)
		}
	}
	return nil
}

// roleIsCurrent reports whether role already has the attributes Ensure gives it and its password.
// Reading that takes pg_authid, which only a superuser may read; without it, it reports false.
func (a *AccountRoles) roleIsCurrent(ctx context.Context, q Querier, role string) (bool, error) {
	var readable bool
	if err := q.QueryRow(ctx, "SELECT has_table_privilege('pg_catalog.pg_authid', 'SELECT')").Scan(&readable); err != nil || !readable {
		return false, err
	}
	var attrs bool
	var secret string
	if err := q.QueryRow(ctx, `SELECT rolcanlogin AND NOT rolsuper AND NOT rolcreatedb AND NOT rolcreaterole
			AND rolinherit AND NOT rolbypassrls AND NOT rolreplication, coalesce(rolpassword, '')
		FROM pg_authid WHERE rolname = $1`, role).Scan(&attrs, &secret); err != nil {
		return false, err
	}
	return attrs && scramSecretMatches(secret, a.password(role)), nil
}

// scramSecretMatches reports whether secret, a SCRAM-SHA-256 verifier as Postgres stores it
// ("SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>", RFC 5803), is password's. The
// password must be ASCII (SASLprep leaves it as it is): the derived ones are hex.
func scramSecretMatches(secret, password string) bool {
	rest, ok := strings.CutPrefix(secret, "SCRAM-SHA-256$")
	if !ok {
		return false
	}
	params, keys, ok := strings.Cut(rest, "$")
	if !ok {
		return false
	}
	iterText, saltText, ok := strings.Cut(params, ":")
	if !ok {
		return false
	}
	storedText, serverText, ok := strings.Cut(keys, ":")
	if !ok {
		return false
	}
	iterations, err := strconv.Atoi(iterText)
	if err != nil || iterations < 1 {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(saltText)
	stored, err2 := base64.StdEncoding.DecodeString(storedText)
	server, err3 := base64.StdEncoding.DecodeString(serverText)
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return false
	}
	mac := func(key []byte, msg string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(msg))
		return m.Sum(nil)
	}
	clientKey := sha256.Sum256(mac(salted, "Client Key"))
	return hmac.Equal(clientKey[:], stored) && hmac.Equal(mac(salted, "Server Key"), server)
}

// Pool is role's read pool, made (and the role brought up to date) the first time it is asked for.
func (a *AccountRoles) Pool(ctx context.Context, role string) (*pgxpool.Pool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.pools[role]; p != nil {
		return p, nil
	}
	if cp := accountPoolCache.Load(); cp != nil {
		if p, ok := (*cp).Get(a.readonly, role); ok {
			a.pools[role] = p
			if a.cached == nil {
				a.cached = map[string]bool{}
			}
			a.cached[role] = true
			return p, nil
		}
	}
	if err := a.Ensure(ctx, a.owner, role); err != nil {
		return nil, err
	}
	cfg := a.readonly.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, a.password(role)
	cfg.MaxConns = accountPoolConns
	cfg.MinConns = 0
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	a.pools[role] = p
	if cp := accountPoolCache.Load(); cp != nil && (*cp).Put(a.readonly, role, p) {
		if a.cached == nil {
			a.cached = map[string]bool{}
		}
		a.cached[role] = true
	}
	return p, nil
}

func (a *AccountRoles) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for role, p := range a.pools {
		if !a.cached[role] {
			p.Close()
		}
		delete(a.pools, role)
		delete(a.cached, role)
	}
}
