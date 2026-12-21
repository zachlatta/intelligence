package accounts

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// SQLReadTokenPrefix is the prefix of a narrow read-only SQL token, accepted only on /api/sql.
const SQLReadTokenPrefix = "isql_"

// DefaultSQLReadTokenTTL and MaxSQLReadTokenTTL bound a read-only SQL token's lifetime.
const (
	DefaultSQLReadTokenTTL = 365 * 24 * time.Hour
	MaxSQLReadTokenTTL     = 10 * 365 * 24 * time.Hour
)

// SQLReadToken is a narrow read-only credential for /api/sql. Token is returned only at creation
// and never stored or returned again.
type SQLReadToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Token      string     `json:"token,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// CreateSQLReadToken issues a new narrow read-only SQL token for a. Only its SHA-256 hash and
// prefix are stored.
func (s *Store) CreateSQLReadToken(ctx context.Context, a Account, name string, ttl time.Duration) (SQLReadToken, error) {
	clean, err := cleanKeyName(name)
	if err != nil {
		return SQLReadToken{}, err
	}
	if ttl < 0 {
		return SQLReadToken{}, &BadInputError{"lifetime must be positive"}
	}
	if ttl == 0 {
		ttl = DefaultSQLReadTokenTTL
	}
	if ttl > MaxSQLReadTokenTTL {
		ttl = MaxSQLReadTokenTTL
	}
	now := s.Now()
	raw := SQLReadTokenPrefix + randomToken()
	prefix := raw[:12]
	out := SQLReadToken{
		Name:      clean,
		Prefix:    prefix,
		Token:     raw,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	err = s.p.QueryRow(ctx, `INSERT INTO sql_read_tokens (account_id, name, token_prefix, token_hash, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`,
		a.ID, clean, prefix, sha(raw), now, out.ExpiresAt).Scan(&out.ID)
	if err != nil {
		return SQLReadToken{}, err
	}
	return out, nil
}

// AuthenticateSQLReadToken validates a narrow read-only SQL token and updates its last_used_at
// (throttled to once per minute). It never accepts any other token kind.
func (s *Store) AuthenticateSQLReadToken(ctx context.Context, token string) (Account, string, error) {
	if !strings.HasPrefix(token, SQLReadTokenPrefix) {
		return Account{}, "", ErrNoSession
	}
	wantHash := sha(token)
	var (
		acct       Account
		id         string
		storedHash string
		revoked    bool
		expiresAt  time.Time
	)
	err := s.p.QueryRow(ctx, `SELECT a.id, a.username, a.role_name, t.id::text, t.token_hash, t.revoked_at IS NOT NULL, t.expires_at
		FROM sql_read_tokens t
		JOIN accounts a ON a.id = t.account_id
		WHERE t.token_hash = $1`, wantHash).
		Scan(&acct.ID, &acct.Username, &acct.Role, &id, &storedHash, &revoked, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, "", ErrNoSession
	}
	if err != nil {
		return Account{}, "", err
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(wantHash)) != 1 {
		return Account{}, "", ErrNoSession
	}
	now := s.Now()
	if revoked {
		return Account{}, "", ErrKeyRevoked
	}
	if !expiresAt.After(now) {
		return Account{}, "", ErrNoSession
	}
	if _, err := s.p.Exec(ctx, `UPDATE sql_read_tokens SET last_used_at = $2 WHERE id = $1
		AND (last_used_at IS NULL OR last_used_at <= $2::timestamptz - interval '1 minute')`, id, now); err != nil {
		return Account{}, "", err
	}
	return acct, id, nil
}

// RevokeSQLReadToken marks a live read-only SQL token revoked. Returns false if not found or
// already revoked.
func (s *Store) RevokeSQLReadToken(ctx context.Context, a Account, id string) (bool, error) {
	if !workflowKeyUUIDRe.MatchString(id) {
		return false, nil
	}
	tag, err := s.p.Exec(ctx, `UPDATE sql_read_tokens SET revoked_at = $3
		WHERE account_id = $1 AND id = $2 AND revoked_at IS NULL`, a.ID, id, s.Now())
	return tag.RowsAffected() == 1, err
}
