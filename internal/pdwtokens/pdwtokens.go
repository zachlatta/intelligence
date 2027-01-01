// Package pdwtokens gives hosts ephemeral, read-only PDW (personal data warehouse) access, the way
// Tailscale gives a node an ephemeral key: nothing long-lived is copied onto a box.
//
// With DEVBOXES_PDW_ISSUER_TOKEN set, the server mints one PDW token per host the broker leases to
// (every ephemeral devbox, and a long-lived host whose broker_lease_hosts.pdw is on) through PDW's
// delegated issuer (POST /api/tokens/children, PDW's docs/agents/access-tokens.md), which can only
// mint, list and revoke its own short-lived agent tokens. PDW has no read-only child, so the server
// keeps the token, and the host gets in its lease sync (POST /api/broker/leases/sync) a key of its
// own to the server's PDW route (RoutePrefix, internal/web/host_pdw.go), which passes on PDW's read
// tools and nothing else. The host writes the key RAM-only beside its leased logins
// (internal/devboxsecrets) for the pdw CLI. The token, and the key with it, is replaced before half
// its idle timeout (or TTL) has passed, so it never idles out under an agent, and a box that stops
// syncing holds a key that ends on its own. When the host's teardown starts
// (subbroker.RevokeHostTx) or it stops taking PDW access, the key opens nothing at once, and the
// sweep revokes the token in PDW (DELETE /api/tokens/children/{id}).
//
// State is credentials of kind host_pdw: one row per minted token, its secret sealed with
// INTELLIGENCE_SECRETS_KEY and the host's key kept as a hash, so read-only SQL shows which host
// holds which PDW token id until when, and never the token or the key.
package pdwtokens

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbox"
)

const (
	// DefaultTTL is a token's hard end in PDW, and MaxTTL PDW's own bound for an issuer's child.
	DefaultTTL = 24 * time.Hour
	MaxTTL     = 24 * time.Hour
	// DefaultIdleTimeout is how long PDW lets the token go unused; PDW takes 5 minutes to an hour.
	DefaultIdleTimeout = time.Hour
	MinIdleTimeout     = 5 * time.Minute
	MaxIdleTimeout     = time.Hour
	// RotateGrace is how long a replaced token keeps working, for a request already under way.
	RotateGrace = 5 * time.Minute
	// RoutePrefix is where on this server a host's key reaches PDW: PDW's own paths follow it.
	RoutePrefix = "/api/host-pdw"
	// KeyPrefix starts every host's key, so one is never mistaken for a PDW token.
	KeyPrefix = "ihp_"

	clientName   = "intelligence" // who the server is to PDW when it mints and revokes
	childrenPath = "/api/tokens/children"
	// childPrefix starts a child's name: PDW takes only its prefixes for runs and bot turns, and a
	// host's token is neither, so its labels say so.
	childPrefix  = "intelligence-run-"
	maxChildName = 64
)

// Revoke reasons (credentials.revoke_reason).
const (
	ReasonTeardown = "teardown"
	ReasonPolicy   = "policy"
	ReasonRotated  = "rotated"
	ReasonExpired  = "expired"
	ReasonManual   = "manual"
)

// ErrNoAccess is a key that opens no PDW access: wrong, ended, or its host's access is over.
var ErrNoAccess = errors.New("no live PDW access for this key")

// issuerRe is an issued PDW token. PDW's master secret does not look like one.
var issuerRe = regexp.MustCompile(`^pdw_[a-z0-9]+_[A-Za-z0-9_-]+$`)

// Config is the server's PDW token settings, from its environment.
type Config struct {
	BaseURL     string // PDW's HTTPS origin
	IssuerToken string // PDW's delegated issuer (scope issuer), never its master secret
	TTL         time.Duration
	IdleTimeout time.Duration
}

// ParseConfig reads DEVBOXES_PDW_ISSUER_TOKEN (unset: nil, no PDW access for hosts), the origin
// from DEVBOXES_PDW_URL or else PDW_URL, DEVBOXES_PDW_TOKEN_TTL and DEVBOXES_PDW_IDLE_TIMEOUT
// (Go durations). It refuses anything but an issued PDW token, so the master secret is never taken,
// and the DEVBOXES_PDW_ADMIN_TOKEN this replaced. An error never carries the secret.
func ParseConfig(getenv func(string) string) (*Config, error) {
	if strings.TrimSpace(getenv("DEVBOXES_PDW_ADMIN_TOKEN")) != "" {
		return nil, errors.New("DEVBOXES_PDW_ADMIN_TOKEN is no longer used: remove it, and set DEVBOXES_PDW_ISSUER_TOKEN to a PDW issuer token (pdw token create --scope issuer)")
	}
	secret := strings.TrimSpace(getenv("DEVBOXES_PDW_ISSUER_TOKEN"))
	if secret == "" {
		return nil, nil
	}
	if !issuerRe.MatchString(secret) {
		return nil, errors.New("DEVBOXES_PDW_ISSUER_TOKEN must be a PDW issuer token (pdw_..., from pdw token create --scope issuer), without a client name; never PDW's master secret")
	}
	base, ok := origin(URL(getenv))
	if !ok {
		return nil, errors.New("DEVBOXES_PDW_ISSUER_TOKEN needs PDW's HTTPS origin in DEVBOXES_PDW_URL or PDW_URL")
	}
	c := &Config{BaseURL: base, IssuerToken: secret, TTL: DefaultTTL, IdleTimeout: DefaultIdleTimeout}
	var err error
	if c.TTL, err = duration(getenv("DEVBOXES_PDW_TOKEN_TTL"), DefaultTTL); err != nil || c.TTL < time.Hour || c.TTL > MaxTTL {
		return nil, fmt.Errorf("DEVBOXES_PDW_TOKEN_TTL: want 1h to %s", MaxTTL)
	}
	if c.IdleTimeout, err = duration(getenv("DEVBOXES_PDW_IDLE_TIMEOUT"), DefaultIdleTimeout); err != nil || c.IdleTimeout < MinIdleTimeout || c.IdleTimeout > MaxIdleTimeout {
		return nil, fmt.Errorf("DEVBOXES_PDW_IDLE_TIMEOUT: want %s to %s", MinIdleTimeout, MaxIdleTimeout)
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

// Client is PDW's delegated-issuer API.
type Client struct {
	BaseURL     string
	IssuerToken string
	HTTP        *http.Client // default: 30s, never following a redirect
}

// Request asks for one host's token. PDW refuses a TTL over MaxTTL or an idle timeout over MaxIdleTimeout.
type Request struct {
	Host        string
	TTL         time.Duration
	IdleTimeout time.Duration
}

// Minted is a new token: PDW's id for it, the name it authenticates as, its bearer secret and its
// hard end.
type Minted struct {
	ID         string
	ClientName string
	Secret     string
	ExpiresAt  time.Time
}

// childRequest is POST /api/tokens/children's body, exactly: PDW refuses an unknown field.
type childRequest struct {
	Name        string            `json:"name"`
	Scope       string            `json:"scope"`
	TTL         string            `json:"ttl"`
	IdleTimeout string            `json:"idle_timeout"`
	Labels      map[string]string `json:"labels"`
}

// childName names host's token in PDW, a long host name cut short with a hash of the whole.
func childName(host string) string {
	if name := childPrefix + host; len(name) <= maxChildName {
		return name
	}
	sum := sha256.Sum256([]byte(host))
	tail := "-" + hex.EncodeToString(sum[:4])
	return childPrefix + host[:maxChildName-len(childPrefix)-len(tail)] + tail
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
	req.Header.Set("Authorization", "Bearer "+clientName+":"+c.IssuerToken)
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

// Mint asks PDW for a child of the issuer: agent scope, the only one PDW gives a child. It names no
// workflow or bot for PDW's mutation policies, so nothing it proposed could approve itself.
func (c *Client) Mint(ctx context.Context, r Request) (Minted, error) {
	req := childRequest{Name: childName(r.Host), Scope: "agent", TTL: r.TTL.String(), IdleTimeout: r.IdleTimeout.String(),
		Labels: map[string]string{"run_id": "host-" + r.Host, "workflow_id": "host-read-access", "host": r.Host}}
	status, body, err := c.do(ctx, http.MethodPost, childrenPath, req)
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
	return Minted{ID: out.Info.ID, ClientName: req.Name, Secret: out.Token, ExpiresAt: out.Info.ExpiresAt}, nil
}

// Revoke ends a token in PDW. One this issuer does not have is revoked too: PDW dropped it, or it
// died with an earlier issuer.
func (c *Client) Revoke(ctx context.Context, id string) error {
	status, body, err := c.do(ctx, http.MethodDelete, childrenPath+"/"+url.PathEscape(id), nil)
	if err != nil {
		return fmt.Errorf("PDW revoke: %w", err)
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return pdwError("revoke", status, body)
	}
	return nil
}

// Delivery is what a host gets in its lease sync: enough for the pdw CLI's config.json, once the
// host puts the address it reaches this server at before BasePath. Token is the host's key, never
// PDW's token.
type Delivery struct {
	BasePath   string    `json:"basePath"`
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
	return &Issuer{DB: db, Box: box, Client: &Client{BaseURL: cfg.BaseURL, IssuerToken: cfg.IssuerToken}, TTL: cfg.TTL, IdleTimeout: cfg.IdleTimeout}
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

// hostKey is the key a host holds for the token whose secret this is. It follows from the secret (32
// random bytes in PDW), so the same one goes out on every sync, and gives nothing of it away.
func hostKey(id, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("host-pdw-access\x00" + id))
	return KeyPrefix + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func keyHash(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

func delivery(id, host, secret, tokenID string, expires time.Time) *Delivery {
	return &Delivery{BasePath: RoutePrefix, ClientName: host, Token: hostKey(id, secret), TokenID: tokenID, ExpiresAt: expires}
}

// eligible is whether the broker leases to the host and gives it PDW access, for SQL expressions
// naming the account and the host (placeholders such as $1, or a row's columns).
func eligible(account, host string) string {
	return `EXISTS (SELECT 1 FROM broker_lease_hosts h
	WHERE h.account_id = ` + account + ` AND h.host = ` + host + ` AND h.enabled AND h.pdw
	  AND EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.host AND k.account_id = h.account_id))`
}

// Deliver is host's PDW access for its lease sync: that of its live token, or of a new one when it
// has none or its live one is due to be replaced, or nil when it takes no PDW access (any live token it held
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
			id, tokenID     string
			sealed          []byte
			issued, expires time.Time
			idleS           int
		)
		err := tx.QueryRow(ctx, `SELECT id::text, state->>'token_id', sealed, created_at, expires_at, coalesce(extract(epoch FROM idle_timeout), 0)::int
			FROM credentials WHERE kind = 'host_pdw' AND account_id = $1 AND host = $2 AND revoked_at IS NULL`, account, host).
			Scan(&id, &tokenID, &sealed, &issued, &expires, &idleS)
		switch {
		case err == nil:
			life := min(expires.Sub(issued), time.Duration(idleS)*time.Second)
			if now.Before(issued.Add(life/2)) && now.Before(expires) {
				secret, err := i.Box.Open(sealed, aad(id, account, host))
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE credentials SET state = state || jsonb_build_object('synced_at', $2::timestamptz, 'syncs', (state->>'syncs')::int + 1) WHERE id = $1`, id, now); err != nil {
					return err
				}
				d = delivery(id, host, string(secret), tokenID, expires)
				return nil
			}
			if now.Before(expires) {
				if secret, err := i.Box.Open(sealed, aad(id, account, host)); err == nil {
					held = delivery(id, host, string(secret), tokenID, expires)
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = $2, revoke_reason = $3 WHERE id = $1`, id, now, ReasonRotated); err != nil {
				return err
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		m, err := i.Client.Mint(ctx, Request{Host: host, TTL: i.ttl(), IdleTimeout: i.idle()})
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
		if _, err := tx.Exec(ctx, `INSERT INTO credentials (kind, id, account_id, host, name, sealed, created_at, expires_at, idle_timeout, token_hash, state)
			VALUES ('host_pdw', $1, $2, $3, $5, $6, $7, $8, nullif(make_interval(secs => $9), '0'), $10,
				jsonb_build_object('token_id', $4::text, 'synced_at', $7::timestamptz, 'syncs', 1, 'remote_error', ''))`,
			id, account, host, m.ID, m.ClientName, sealed, now, m.ExpiresAt, int(i.idle()/time.Second), keyHash(hostKey(id, m.Secret))); err != nil {
			return err
		}
		d = delivery(id, host, m.Secret, m.ID, m.ExpiresAt)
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

// Access is one host's way to PDW: the token its key stands for.
type Access struct {
	Account int64
	Host    string
	TokenID string // PDW's id for the token
	id      string
	client  string
	secret  string
}

// Authorization is the header the server sends PDW for the host, in place of the host's own.
func (a Access) Authorization() string { return "Bearer " + a.client + ":" + a.secret }

// Access is what key opens, or ErrNoAccess. It holds while the token is live and the host takes PDW
// access, and for RotateGrace after a newer one replaced it.
func (i *Issuer) Access(ctx context.Context, key string) (Access, error) {
	if i == nil || !strings.HasPrefix(key, KeyPrefix) {
		return Access{}, ErrNoAccess
	}
	now := i.now()
	var a Access
	var sealed []byte
	err := i.DB.QueryRow(ctx, `SELECT t.id::text, t.account_id, t.host, t.state->>'token_id', t.name, t.sealed FROM credentials t
		WHERE t.token_hash = $1 AND t.kind = 'host_pdw' AND t.expires_at > $2
		  AND (t.revoked_at IS NULL OR t.revoke_reason = 'rotated' AND t.revoked_at > $3)
		  AND `+eligible("t.account_id", "t.host"), keyHash(key), now, now.Add(-RotateGrace)).
		Scan(&a.id, &a.Account, &a.Host, &a.TokenID, &a.client, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Access{}, ErrNoAccess
	}
	if err != nil {
		return Access{}, err
	}
	secret, err := i.Box.Open(sealed, aad(a.id, a.Account, a.Host))
	if err != nil {
		return Access{}, err
	}
	a.secret = string(secret)
	_, err = i.DB.Exec(ctx, `UPDATE credentials SET last_used_at = $2
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at <= $2::timestamptz - interval '1 minute')`, a.id, now)
	return a, err
}

// Refused records that PDW no longer takes a's token (it idled out, or its issuer is gone), so the
// host's next sync mints another.
func (i *Issuer) Refused(ctx context.Context, a Access) error {
	_, err := i.DB.Exec(ctx, `UPDATE credentials SET revoked_at = $2, revoke_reason = $3
		WHERE id = $1 AND revoked_at IS NULL`, a.id, i.now(), ReasonRotated)
	return err
}

// RevokeHostTx ends host's live PDW token here, and one just replaced that still had its grace, in
// the caller's transaction (a devbox's teardown, with its leases); the sweep revokes them in PDW.
func RevokeHostTx(ctx context.Context, tx pgx.Tx, host, reason string, now time.Time) (int, error) {
	if _, err := tx.Exec(ctx, `UPDATE credentials SET revoke_reason = $2
		WHERE kind = 'host_pdw' AND host = $1 AND revoke_reason = 'rotated' AND NOT state ? 'remote_revoked_at'`, host, reason); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = $2, revoke_reason = $3
		WHERE kind = 'host_pdw' AND host = $1 AND revoked_at IS NULL`, host, now, reason)
	return int(tag.RowsAffected()), err
}

// Sweep marks live tokens past their end expired, revokes those of hosts that no longer take PDW
// access, and revokes in PDW each token revoked here (a rotated one after RotateGrace). It
// returns how many it revoked in PDW; a failed revoke is kept in state.remote_error and retried.
func (i *Issuer) Sweep(ctx context.Context) (int, error) {
	if i == nil {
		return 0, nil
	}
	now := i.now()
	if _, err := i.DB.Exec(ctx, `UPDATE credentials SET revoked_at = expires_at, revoke_reason = 'expired', state = state || jsonb_build_object('remote_revoked_at', expires_at)
		WHERE kind = 'host_pdw' AND revoked_at IS NULL AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	if _, err := i.DB.Exec(ctx, `UPDATE credentials t SET revoked_at = $1, revoke_reason = 'policy'
		WHERE t.kind = 'host_pdw' AND t.revoked_at IS NULL AND NOT `+eligible("t.account_id", "t.host"), now); err != nil {
		return 0, err
	}
	// one already past its end needs no call
	if _, err := i.DB.Exec(ctx, `UPDATE credentials SET state = state || jsonb_build_object('remote_revoked_at', expires_at)
		WHERE kind = 'host_pdw' AND revoked_at IS NOT NULL AND NOT state ? 'remote_revoked_at' AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	rows, err := i.DB.Query(ctx, `SELECT id::text, state->>'token_id', host FROM credentials
		WHERE kind = 'host_pdw' AND revoked_at IS NOT NULL AND NOT state ? 'remote_revoked_at'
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
			if _, err := i.DB.Exec(ctx, `UPDATE credentials SET state = state || jsonb_build_object('remote_error', $2::text) WHERE id = $1`, x.id, rerr.Error()); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if _, err := i.DB.Exec(ctx, `UPDATE credentials SET state = state || jsonb_build_object('remote_revoked_at', $2::timestamptz, 'remote_error', '') WHERE id = $1`, x.id, i.now()); err != nil {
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
