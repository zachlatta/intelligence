// Package pdwtokens gives hosts ephemeral PDW (personal data warehouse) access, the way Tailscale
// gives a node an ephemeral key: nothing long-lived is copied onto a box.
//
// With DEVBOXES_PDW_ADMIN_TOKEN set, the server mints one agent-scope PDW token per host the
// broker leases to (every ephemeral devbox, and a long-lived host whose broker_lease_hosts.pdw is
// on) through PDW's token API (POST /api/auth/tokens), with a hard TTL and an idle timeout. The
// host gets it in its lease sync (POST /api/broker/leases/sync), which writes it RAM-only beside
// its leased logins (internal/devboxsecrets) for the pdw CLI. The token is replaced before half its
// idle timeout (or TTL) has passed, so it never idles out under an agent that is using it, and a
// box that stops syncing (dead, cut off) keeps a token that ends on its own. When the host's
// teardown starts (subbroker.RevokeHostTx) or it stops taking PDW access, the token is revoked
// here at once and in PDW by the sweep (DELETE /api/auth/tokens/{id}).
//
// State is host_pdw_tokens: one row per minted token, its secret sealed with
// INTELLIGENCE_SECRETS_KEY, so read-only SQL shows which host holds which PDW token id until when,
// and never the token.
package pdwtokens

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbox"
)

const (
	// DefaultTTL is a token's hard end in PDW; MaxTTL is PDW's own bound for an agent-scope token
	// that is not a cli_authorize one (183 days), kept well under.
	DefaultTTL = 24 * time.Hour
	MaxTTL     = 30 * 24 * time.Hour
	// DefaultIdleTimeout is how long PDW lets the token go unused; PDW's minimum is an hour.
	DefaultIdleTimeout = 4 * time.Hour
	MinIdleTimeout     = time.Hour
	// RotateGrace is how long a replaced token keeps working, for a request already under way.
	RotateGrace = 5 * time.Minute
	// clientName is who the server is to PDW when it mints and revokes.
	clientName = "intelligence"
)

// Revoke reasons (host_pdw_tokens.revoke_reason).
const (
	ReasonTeardown = "teardown"
	ReasonPolicy   = "policy"
	ReasonRotated  = "rotated"
	ReasonExpired  = "expired"
	ReasonManual   = "manual"
)

// Config is the server's PDW token settings, from its environment.
type Config struct {
	BaseURL     string // PDW's HTTPS origin
	AdminToken  string // a bearer secret PDW lets mint and revoke tokens
	TTL         time.Duration
	IdleTimeout time.Duration
}

// ParseConfig reads DEVBOXES_PDW_ADMIN_TOKEN (unset: nil, no PDW access for hosts), the origin
// from DEVBOXES_PDW_URL or else PDW_URL, DEVBOXES_PDW_TOKEN_TTL and DEVBOXES_PDW_IDLE_TIMEOUT
// (Go durations, or whole days like 7d). An error never carries the secret.
func ParseConfig(getenv func(string) string) (*Config, error) {
	secret := strings.TrimSpace(getenv("DEVBOXES_PDW_ADMIN_TOKEN"))
	if secret == "" {
		return nil, nil
	}
	if strings.ContainsAny(secret, ": \t\r\n") {
		return nil, errors.New("DEVBOXES_PDW_ADMIN_TOKEN must be the bare secret, without a client name or spaces")
	}
	base, ok := origin(URL(getenv))
	if !ok {
		return nil, errors.New("DEVBOXES_PDW_ADMIN_TOKEN needs PDW's HTTPS origin in DEVBOXES_PDW_URL or PDW_URL")
	}
	c := &Config{BaseURL: base, AdminToken: secret, TTL: DefaultTTL, IdleTimeout: DefaultIdleTimeout}
	var err error
	if c.TTL, err = duration(getenv("DEVBOXES_PDW_TOKEN_TTL"), DefaultTTL); err != nil || c.TTL < time.Hour || c.TTL > MaxTTL {
		return nil, fmt.Errorf("DEVBOXES_PDW_TOKEN_TTL: want 1h to %dd", int(MaxTTL/(24*time.Hour)))
	}
	if c.IdleTimeout, err = duration(getenv("DEVBOXES_PDW_IDLE_TIMEOUT"), DefaultIdleTimeout); err != nil || c.IdleTimeout < MinIdleTimeout || c.IdleTimeout > c.TTL {
		return nil, errors.New("DEVBOXES_PDW_IDLE_TIMEOUT: want 1h up to the token's TTL")
	}
	return c, nil
}

// URL is the PDW origin hosts reach, as configured: DEVBOXES_PDW_URL, else PDW_URL ("" for neither).
func URL(getenv func(string) string) string {
	if raw := strings.TrimSpace(getenv("DEVBOXES_PDW_URL")); raw != "" {
		return raw
	}
	return strings.TrimSpace(getenv("PDW_URL"))
}

// origin is raw as an HTTPS origin, or false when it is anything else.
func origin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return "https://" + u.Host, true
}

// duration is time.ParseDuration with a leading whole-days term ("7d", "1d12h"); "" is def.
func duration(raw string, def time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	var total time.Duration
	if i := strings.IndexByte(raw, 'd'); i > 0 {
		days, err := strconv.Atoi(raw[:i])
		if err != nil || days < 0 {
			return 0, errors.New("bad duration")
		}
		total, raw = time.Duration(days)*24*time.Hour, raw[i+1:]
	}
	if raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return 0, errors.New("bad duration")
		}
		total += d
	}
	return total, nil
}

// Client is PDW's token API.
type Client struct {
	BaseURL    string
	AdminToken string
	HTTP       *http.Client // default: 30s, never following a redirect
}

// Request is one token to mint. ClientName must have no ":" (PDW splits the bearer on it) and
// at most 64 characters; a host name, a DNS label, always fits.
type Request struct {
	ClientName  string // what the token authenticates as (the host's name)
	Label       string
	TTL         time.Duration
	IdleTimeout time.Duration
}

// Minted is a new token: PDW's id for it, its bearer secret and its hard end.
type Minted struct {
	ID        string
	Secret    string
	ExpiresAt time.Time
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *Client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+clientName+":"+c.AdminToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, b, nil
}

// pdwError is a refused call, with PDW's own (short) reason; it never carries a token.
func pdwError(op string, status int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return fmt.Errorf("PDW %s: %d %s", op, status, msg)
}

// Mint asks PDW for an agent-scope token (the tools API only: everything the pdw CLI calls).
func (c *Client) Mint(ctx context.Context, r Request) (Minted, error) {
	status, body, err := c.do(ctx, http.MethodPost, "/api/auth/tokens", map[string]string{
		"client_name": r.ClientName, "label": r.Label, "scope": "agent",
		"ttl": r.TTL.String(), "idle_timeout": r.IdleTimeout.String(),
	})
	if err != nil {
		return Minted{}, fmt.Errorf("PDW mint: %w", err)
	}
	if status != http.StatusCreated {
		return Minted{}, pdwError("mint", status, body)
	}
	var out struct {
		Token string `json:"token"`
		Info  struct {
			ID        string    `json:"id"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"info"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" || out.Info.ID == "" {
		return Minted{}, errors.New("PDW mint: unreadable answer")
	}
	return Minted{ID: out.Info.ID, Secret: out.Token, ExpiresAt: out.Info.ExpiresAt}, nil
}

// Revoke ends a token in PDW. One PDW no longer has is revoked too.
func (c *Client) Revoke(ctx context.Context, id string) error {
	status, body, err := c.do(ctx, http.MethodDelete, "/api/auth/tokens/"+url.PathEscape(id), nil)
	if err != nil {
		return fmt.Errorf("PDW revoke: %w", err)
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return pdwError("revoke", status, body)
	}
	return nil
}

// Delivery is what a host gets in its lease sync: enough for the pdw CLI's config.json.
type Delivery struct {
	BaseURL    string    `json:"baseUrl"`
	ClientName string    `json:"clientName"`
	Token      string    `json:"token"`
	TokenID    string    `json:"tokenId"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// Issuer mints, hands over, rotates and revokes hosts' PDW tokens.
type Issuer struct {
	DB          *pgxpool.Pool
	Box         *secretbox.Box
	Client      *Client
	TTL         time.Duration // default DefaultTTL
	IdleTimeout time.Duration // default DefaultIdleTimeout
	Now         func() time.Time
	Logf        func(format string, args ...any)
}

// NewIssuer is an Issuer for cfg, or nil when cfg or box is nil (PDW access for hosts is off).
func NewIssuer(cfg *Config, db *pgxpool.Pool, box *secretbox.Box) *Issuer {
	if cfg == nil || box == nil || db == nil {
		return nil
	}
	return &Issuer{DB: db, Box: box, Client: &Client{BaseURL: cfg.BaseURL, AdminToken: cfg.AdminToken}, TTL: cfg.TTL, IdleTimeout: cfg.IdleTimeout}
}

func (i *Issuer) now() time.Time {
	if i.Now != nil {
		return i.Now().UTC()
	}
	return time.Now().UTC()
}

func (i *Issuer) logf(format string, args ...any) {
	if i.Logf != nil {
		i.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (i *Issuer) ttl() time.Duration {
	if i.TTL > 0 {
		return i.TTL
	}
	return DefaultTTL
}

func (i *Issuer) idle() time.Duration {
	if i.IdleTimeout > 0 {
		return i.IdleTimeout
	}
	return DefaultIdleTimeout
}

func aad(id string, account int64, host string) string {
	return "pdw-token\x00" + id + "\x00" + strconv.FormatInt(account, 10) + "\x00" + host
}

// eligible is whether the broker leases to the host and gives it PDW access, for SQL expressions
// naming the account and the host (placeholders such as $1, or a row's columns).
func eligible(account, host string) string {
	return `EXISTS (SELECT 1 FROM broker_lease_hosts h
	WHERE h.account_id = ` + account + ` AND h.host = ` + host + ` AND h.enabled AND h.pdw
	  AND EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.host AND k.account_id = h.account_id))`
}

// Deliver is host's PDW token for its lease sync: its live one, a new one when it has none or
// its live one is due to be replaced, or nil when it takes no PDW access (any live token it held
// is then revoked). Each host's tokens are minted one at a time (an advisory lock), so two syncs
// at once never mint two.
func (i *Issuer) Deliver(ctx context.Context, account int64, host string) (*Delivery, error) {
	if i == nil {
		return nil, nil
	}
	var d, held *Delivery // held: the live token being replaced, still good until its end
	var minted *Minted
	err := pgx.BeginFunc(ctx, i.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('pdwtokens:' || $1, 0))`, host); err != nil {
			return err
		}
		now := i.now()
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT `+eligible("$1", "$2"), account, host).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			_, err := RevokeHostTx(ctx, tx, host, ReasonPolicy, now)
			return err
		}
		var (
			id, tokenID, name string
			sealed            []byte
			issued, expires   time.Time
			idleS             int
		)
		err := tx.QueryRow(ctx, `SELECT id::text, token_id, client_name, sealed, issued_at, expires_at, idle_timeout_s
			FROM host_pdw_tokens WHERE account_id = $1 AND host = $2 AND revoked_at IS NULL`, account, host).
			Scan(&id, &tokenID, &name, &sealed, &issued, &expires, &idleS)
		switch {
		case err == nil:
			life := min(expires.Sub(issued), time.Duration(idleS)*time.Second)
			if now.Before(issued.Add(life/2)) && now.Before(expires) {
				secret, err := i.Box.Open(sealed, aad(id, account, host))
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE host_pdw_tokens SET last_synced_at = $2, syncs = syncs + 1 WHERE id = $1`, id, now); err != nil {
					return err
				}
				d = &Delivery{BaseURL: i.Client.BaseURL, ClientName: name, Token: string(secret), TokenID: tokenID, ExpiresAt: expires}
				return nil
			}
			if now.Before(expires) {
				if secret, err := i.Box.Open(sealed, aad(id, account, host)); err == nil {
					held = &Delivery{BaseURL: i.Client.BaseURL, ClientName: name, Token: string(secret), TokenID: tokenID, ExpiresAt: expires}
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE host_pdw_tokens SET revoked_at = $2, revoke_reason = $3 WHERE id = $1`, id, now, ReasonRotated); err != nil {
				return err
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		m, err := i.Client.Mint(ctx, Request{ClientName: host, Label: "Intelligence host " + host + " (ephemeral)", TTL: i.ttl(), IdleTimeout: i.idle()})
		if err != nil {
			return err
		}
		minted = &m
		if m.ExpiresAt.IsZero() || m.ExpiresAt.After(now.Add(i.ttl())) {
			m.ExpiresAt = now.Add(i.ttl())
		}
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
			return err
		}
		if sealed, err = i.Box.Seal([]byte(m.Secret), aad(id, account, host)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO host_pdw_tokens (id, account_id, host, token_id, client_name, sealed, issued_at, expires_at,
				idle_timeout_s, last_synced_at, syncs)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $7, 1)`,
			id, account, host, m.ID, host, sealed, now, m.ExpiresAt, int(i.idle()/time.Second)); err != nil {
			return err
		}
		d = &Delivery{BaseURL: i.Client.BaseURL, ClientName: host, Token: m.Secret, TokenID: m.ID, ExpiresAt: m.ExpiresAt}
		return nil
	})
	if err != nil {
		if minted != nil {
			// minted but not recorded: end it now rather than leave it to its TTL
			if rerr := i.Client.Revoke(context.WithoutCancel(ctx), minted.ID); rerr != nil {
				i.logf("pdw tokens: %s: revoke unrecorded token %s: %v", host, minted.ID, rerr)
			}
		}
		if held != nil {
			// PDW could not mint its replacement: keep the one the host holds (not yet ended)
			// and try again on its next sync
			i.logf("pdw tokens: %s: rotate: %v", host, err)
			return held, nil
		}
		return nil, err
	}
	return d, nil
}

// RevokeHostTx ends host's live PDW token here, in the caller's transaction (a devbox's teardown,
// with its leases); the sweep revokes it in PDW.
func RevokeHostTx(ctx context.Context, tx pgx.Tx, host, reason string, now time.Time) (int, error) {
	tag, err := tx.Exec(ctx, `UPDATE host_pdw_tokens SET revoked_at = $2, revoke_reason = $3
		WHERE host = $1 AND revoked_at IS NULL`, host, now, reason)
	return int(tag.RowsAffected()), err
}

// Sweep marks live tokens past their end expired, revokes those of hosts that no longer take PDW
// access, and revokes in PDW each token revoked here (a rotated one after RotateGrace). It
// returns how many it revoked in PDW; a failed revoke is kept in remote_error and retried.
func (i *Issuer) Sweep(ctx context.Context) (int, error) {
	if i == nil {
		return 0, nil
	}
	now := i.now()
	if _, err := i.DB.Exec(ctx, `UPDATE host_pdw_tokens SET revoked_at = expires_at, revoke_reason = 'expired', remote_revoked_at = expires_at
		WHERE revoked_at IS NULL AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	if _, err := i.DB.Exec(ctx, `UPDATE host_pdw_tokens t SET revoked_at = $1, revoke_reason = 'policy'
		WHERE t.revoked_at IS NULL AND NOT `+eligible("t.account_id", "t.host"), now); err != nil {
		return 0, err
	}
	// one already past its end needs no call
	if _, err := i.DB.Exec(ctx, `UPDATE host_pdw_tokens SET remote_revoked_at = expires_at
		WHERE revoked_at IS NOT NULL AND remote_revoked_at IS NULL AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	rows, err := i.DB.Query(ctx, `SELECT id::text, token_id, host FROM host_pdw_tokens
		WHERE revoked_at IS NOT NULL AND remote_revoked_at IS NULL
		  AND (revoke_reason <> 'rotated' OR revoked_at <= $1)
		ORDER BY revoked_at`, now.Add(-RotateGrace))
	if err != nil {
		return 0, err
	}
	type due struct{ id, tokenID, host string }
	ds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
		var x due
		return x, r.Scan(&x.id, &x.tokenID, &x.host)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, x := range ds {
		if rerr := i.Client.Revoke(ctx, x.tokenID); rerr != nil {
			errs = append(errs, fmt.Errorf("%s token %s: %w", x.host, x.tokenID, rerr))
			if _, err := i.DB.Exec(ctx, `UPDATE host_pdw_tokens SET remote_error = $2 WHERE id = $1`, x.id, rerr.Error()); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if _, err := i.DB.Exec(ctx, `UPDATE host_pdw_tokens SET remote_revoked_at = $2, remote_error = '' WHERE id = $1`, x.id, i.now()); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// Run sweeps every interval (default a minute) until ctx ends.
func (i *Issuer) Run(ctx context.Context, every time.Duration) {
	if i == nil {
		return
	}
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := i.Sweep(ctx); err != nil && ctx.Err() == nil {
			i.logf("pdw tokens: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
