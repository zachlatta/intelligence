package accounts

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// MCPToken is an account MCP credential for reads and proposing/withdrawing changes.
// It never authorizes approval. Token is returned only at creation.
type MCPToken struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (s *Store) CreateMCPToken(ctx context.Context, a Account) (MCPToken, error) {
	now := s.Now()
	tok := MCPToken{Token: "imcp_" + randomToken(), ExpiresAt: now.Add(90 * 24 * time.Hour)}
	err := pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO credentials (kind,account_id,token_hash,created_at,expires_at) VALUES ('mcp',$1,$2,$3,$4) RETURNING id`, a.ID, tokenHash(tok.Token), now, tok.ExpiresAt).Scan(&tok.ID); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(a.ID),
			Action:     "mcp_token.create",
			ObjectType: "mcp_token",
			ObjectID:   tok.ID,
			Summary:    map[string]any{"token_id": tok.ID, "expires_at": tok.ExpiresAt},
		})
	})
	return tok, err
}

// MCPAccount authenticates only MCP tokens, without writing any application state.
func (s *Store) MCPAccount(ctx context.Context, token string) (Account, error) {
	a, _, err := s.MCPIdentity(ctx, token)
	return a, err
}

// MCPIdentity authenticates and returns the durable token id for proposal ownership.
func (s *Store) MCPIdentity(ctx context.Context, token string) (Account, string, error) {
	var a Account
	var id string
	err := s.p.QueryRow(ctx, `SELECT a.id,a.username,a.role_name,t.id::text FROM credentials t JOIN accounts a ON a.id=t.account_id
 WHERE t.token_hash=$1 AND t.kind='mcp' AND t.revoked_at IS NULL AND t.expires_at>$2`, tokenHash(token), s.Now()).Scan(&a.ID, &a.Username, &a.Role, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, "", ErrNoSession
	}
	return a, id, err
}

func (s *Store) RevokeMCPToken(ctx context.Context, a Account, id string) (bool, error) {
	var revoked bool
	err := pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM credentials WHERE account_id=$1 AND id::text=$2 AND kind='mcp'`, a.ID, id)
		if err != nil {
			return err
		}
		revoked = tag.RowsAffected() == 1
		if !revoked {
			return nil
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     s.Now(),
			AccountID:     audit.AccountID(a.ID),
			Action:        "mcp_token.revoke",
			ObjectType:    "mcp_token",
			ObjectID:      id,
			DeletedCounts: map[string]int64{"mcp_tokens": 1},
		})
	})
	return revoked, err
}
