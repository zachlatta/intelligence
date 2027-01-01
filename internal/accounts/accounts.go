// Package accounts holds who can sign in, their browsers' sessions, and the hosts each owns.
//
// An account signs in with a username and password. A host joins an account by showing a short
// code that a signed-in account enters; the host then collects its own key, which it streams with.
// Only hashes of passwords, session tokens, codes and keys are stored. Everything an account reads
// it reads through its own Postgres role (Reader), scoped to its own rows by row-level security.
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

type Account struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"-"` // the Postgres role it reads as
}

var (
	ErrTaken            = errors.New("that username is taken")
	ErrBadCredentials   = errors.New("wrong username or password")
	ErrNoSession        = errors.New("not signed in")
	ErrNoSuchCode       = errors.New("no host is waiting with that code (codes last an hour)")
	ErrHostTaken        = errors.New("a host with that name belongs to another account")
	ErrNotClaimed       = errors.New("not claimed yet")
	ErrNoSuchEnrollment = errors.New("no such enrollment, or it expired")
	ErrNoSuchHost       = errors.New("no such host in this account")
	ErrNoSuchSession    = errors.New("no such session in this account")
)

// BadInputError is a username or password that cannot be used, and why.
type BadInputError struct{ Reason string }

func (e *BadInputError) Error() string { return e.Reason }

const (
	// SessionLife is how long a browser stays signed in.
	SessionLife = 30 * 24 * time.Hour
	// EnrollmentLife is how long a host's code can be entered.
	EnrollmentLife = time.Hour
	minPassword    = 12
	maxPassword    = 1024
)

var usernameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type Store struct {
	p     *pgxpool.Pool
	roles *db.AccountRoles
	Now   func() time.Time
	// SignInKey keys the hashes that failed sign-ins of unknown usernames are counted under.
	SignInKey []byte
	// Joined, when set, writes what each new account starts with, as it is made.
	Joined func(ctx context.Context, tx pgx.Tx, account int64) error
	hasher *passwordHasher
}

// New keeps accounts in owner's database, each reading through its role from roles.
func New(owner *pgxpool.Pool, roles *db.AccountRoles) *Store {
	return &Store{p: owner, roles: roles, Now: time.Now, SignInKey: []byte(randomToken()), hasher: sharedHasher}
}

// Reader is the pool a's pages read through: it sees only a's own rows.
func (s *Store) Reader(ctx context.Context, a Account) (*pgxpool.Pool, error) {
	return s.roles.Pool(ctx, a.Role)
}

// SQLReader is the pool for queries a's callers write themselves. It sees what Reader does, but
// has its own connections, so slow queries never keep a page waiting.
func (s *Store) SQLReader(ctx context.Context, a Account) (*pgxpool.Pool, error) {
	return s.roles.SQLPool(ctx, a.Role)
}

func normalize(username string) string { return strings.ToLower(strings.TrimSpace(username)) }

func checkPassword(pw string) error {
	switch {
	case len(pw) < minPassword:
		return &BadInputError{fmt.Sprintf("use a password of at least %d characters", minPassword)}
	case len(pw) > maxPassword:
		return &BadInputError{fmt.Sprintf("use a password of at most %d characters", maxPassword)}
	}
	return nil
}

func (s *Store) Create(ctx context.Context, username, password string) (Account, error) {
	username = normalize(username)
	if !usernameRE.MatchString(username) {
		return Account{}, &BadInputError{"use a username of 1 to 32 lowercase letters, digits, '-' and '_'"}
	}
	if err := checkPassword(password); err != nil {
		return Account{}, err
	}
	hash, err := s.hasher.hash(ctx, password)
	if err != nil {
		return Account{}, err
	}
	a := Account{Username: username}
	err = pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT nextval(pg_get_serial_sequence('accounts', 'id'))").Scan(&a.ID); err != nil {
			return err
		}
		if a.Role, err = s.roles.RoleName(a.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name, created_at, password_changed_at)
			VALUES ($1, $2, $3, $4, $5, $5)`, a.ID, a.Username, hash, a.Role, s.Now()); err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "accounts_username_key" {
				return ErrTaken
			}
			return err
		}
		if err := s.roles.Ensure(ctx, tx, a.Role); err != nil {
			return err
		}
		if s.Joined != nil {
			if err := s.Joined(ctx, tx, a.ID); err != nil {
				return err
			}
		}
		actor := audit.ActorFrom(ctx)
		if actor.Kind == audit.ActorServer {
			actor.Kind = audit.ActorBrowser
		}
		if actor.ID == "" {
			actor.ID = a.Username
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  s.Now(),
			AccountID:  audit.AccountID(a.ID),
			Actor:      actor,
			Action:     "account.create",
			ObjectType: "account",
			ObjectID:   strconv.FormatInt(a.ID, 10),
			Summary:    map[string]any{"username": a.Username},
		})
	})
	if err != nil {
		return Account{}, err
	}
	return a, nil
}

// Authenticate is the account with username and password, or ErrBadCredentials.
func (s *Store) Authenticate(ctx context.Context, username, password string) (Account, error) {
	a := Account{Username: normalize(username)}
	var hash string
	err := s.p.QueryRow(ctx, "SELECT id, role_name, password_hash FROM accounts WHERE username = $1", a.Username).Scan(&a.ID, &a.Role, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := s.hasher.verify(ctx, dummyHash, password); err != nil { // take as long as for a real account
			return Account{}, err
		}
		return Account{}, ErrBadCredentials
	}
	if err != nil {
		return Account{}, err
	}
	if ok, err := s.hasher.verify(ctx, hash, password); err != nil {
		return Account{}, err
	} else if !ok {
		return Account{}, ErrBadCredentials
	}
	return a, nil
}

// LookupAccountID returns the account ID for username when one exists, or (0, false, nil).
func (s *Store) LookupAccountID(ctx context.Context, username string) (int64, bool, error) {
	var id int64
	err := s.p.QueryRow(ctx, "SELECT id FROM accounts WHERE username = $1", normalize(username)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// AccountByID returns the account with id and when its password was last changed, or ErrNoSession.
func (s *Store) AccountByID(ctx context.Context, id int64) (Account, time.Time, error) {
	if id <= 0 {
		return Account{}, time.Time{}, ErrNoSession
	}
	var (
		a         Account
		changedAt time.Time
	)
	err := s.p.QueryRow(ctx, "SELECT id, username, role_name, password_changed_at FROM accounts WHERE id = $1", id).
		Scan(&a.ID, &a.Username, &a.Role, &changedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, time.Time{}, ErrNoSession
	}
	return a, changedAt, err
}

// ChangePassword sets account id's password, given its current one, and ends all its sessions, MCP tokens
// and read-only SQL tokens.
func (s *Store) ChangePassword(ctx context.Context, id int64, current, next string) error {
	var hash string
	if err := s.p.QueryRow(ctx, "SELECT password_hash FROM accounts WHERE id = $1", id).Scan(&hash); err != nil {
		return err
	}
	if ok, err := s.hasher.verify(ctx, hash, current); err != nil {
		return err
	} else if !ok {
		return ErrBadCredentials
	}
	if err := checkPassword(next); err != nil {
		return err
	}
	newHash, err := s.hasher.hash(ctx, next)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		now := s.Now()
		if _, err := tx.Exec(ctx, "UPDATE accounts SET password_hash = $2, password_changed_at = $3 WHERE id = $1", id, newHash, now); err != nil {
			return err
		}
		mcpTag, err := tx.Exec(ctx, "DELETE FROM credentials WHERE account_id = $1 AND kind = 'mcp'", id)
		if err != nil {
			return err
		}
		sessTag, err := tx.Exec(ctx, "DELETE FROM credentials WHERE account_id = $1 AND kind = 'session'", id)
		if err != nil {
			return err
		}
		sqlTag, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = $2
			WHERE account_id = $1 AND kind = 'sql' AND revoked_at IS NULL AND expires_at > $2`, id, now)
		if err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     now,
			AccountID:     audit.AccountID(id),
			Action:        "account.password_change",
			ObjectType:    "account",
			ObjectID:      strconv.FormatInt(id, 10),
			Summary:       map[string]any{"changed_fields": []string{"password"}},
			DeletedCounts: map[string]int64{"sessions": sessTag.RowsAffected(), "mcp_tokens": mcpTag.RowsAffected(), "sql_read_tokens": sqlTag.RowsAffected()},
		}); err != nil {
			return err
		}
		if sessTag.RowsAffected() > 0 {
			return audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt:     now,
				AccountID:     audit.AccountID(id),
				Action:        "session.revoke_all",
				ObjectType:    "session",
				ObjectID:      "all",
				Summary:       map[string]any{"reason": "password_change"},
				DeletedCounts: map[string]int64{"sessions": sessTag.RowsAffected()},
			})
		}
		return nil
	})
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// tokenHash is what credentials keeps of a token. Every kind of token is in that one table, so each check of one
// says which kind it takes: without it, a token would open another kind's door.
func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// sha is the same hash in hex, as host_keys and an enrollment's secret keep it.
func sha(s string) string { return hex.EncodeToString(tokenHash(s)) }

type SessionMetadata struct {
	UserAgent       string
	CreatedFromPath string
	ClientIP        string
}

// StartSession signs a browser in as a: the token goes in its cookie.
func (s *Store) StartSession(ctx context.Context, a Account, meta SessionMetadata) (token string, expires time.Time, err error) {
	token, now := randomToken(), s.Now()
	expires = now.Add(SessionLife)
	ua := meta.UserAgent[:min(len(meta.UserAgent), 1024)]
	ua = strings.ReplaceAll(strings.ToValidUTF8(ua, ""), "\x00", "")
	clientIP := strings.TrimSpace(meta.ClientIP)
	err = pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		var sessionID string
		if err := tx.QueryRow(ctx, `INSERT INTO credentials (kind, token_hash, account_id, created_at, expires_at, last_used_at, state)
			VALUES ('session', $1, $2, $3, $4, $3, jsonb_build_object('user_agent', $5::text, 'path', $6::text, 'ip', $7::text)) RETURNING id::text`,
			tokenHash(token), a.ID, now, expires, ua, meta.CreatedFromPath, clientIP).Scan(&sessionID); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now,
			AccountID: audit.AccountID(a.ID),
			Actor: audit.Actor{
				Kind:       audit.ActorBrowser,
				ID:         a.Username,
				SessionID:  sessionID,
				Device:     audit.ParseDevice(ua),
				ClientAddr: clientIP,
			},
			Action:     "session.sign_in",
			ObjectType: "session",
			ObjectID:   sessionID,
			Summary:    map[string]any{"from": meta.CreatedFromPath},
		})
	})
	return token, expires, err
}

type BrowserSession struct {
	Account
	SessionID       string
	UserAgent       string
	ClientIP        string
	ExpiresAt       time.Time
	CreatedFromPath string
}

func (s *Store) Session(ctx context.Context, token string) (BrowserSession, error) {
	if token == "" {
		return BrowserSession{}, ErrNoSession
	}
	var session BrowserSession
	// last_used_at is kept to the minute, so most requests write nothing
	err := s.p.QueryRow(ctx, `WITH seen AS (
			UPDATE credentials SET last_used_at = $2
			WHERE token_hash = $1 AND kind = 'session' AND revoked_at IS NULL AND expires_at > $2 AND last_used_at < $2 - interval '1 minute')
		SELECT a.id, a.username, a.role_name, s.id::text, s.state->>'user_agent', s.state->>'ip', s.expires_at, s.state->>'path'
		FROM credentials s JOIN accounts a ON a.id = s.account_id
		WHERE s.token_hash = $1 AND s.kind = 'session' AND s.revoked_at IS NULL AND s.expires_at > $2`, tokenHash(token), s.Now()).
		Scan(&session.ID, &session.Username, &session.Role, &session.SessionID, &session.UserAgent, &session.ClientIP, &session.ExpiresAt, &session.CreatedFromPath)
	if errors.Is(err, pgx.ErrNoRows) {
		return BrowserSession{}, ErrNoSession
	}
	return session, err
}

func (s *Store) EndSession(ctx context.Context, token string) error {
	now := s.Now()
	return pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		var (
			sessionID string
			accountID int64
			username  string
			ua        string
			clientIP  string
		)
		err := tx.QueryRow(ctx, `DELETE FROM credentials s USING accounts a
			WHERE s.token_hash = $1 AND s.kind = 'session' AND a.id = s.account_id
			RETURNING s.id::text, s.account_id, a.username, s.state->>'user_agent', s.state->>'ip'`, tokenHash(token)).
			Scan(&sessionID, &accountID, &username, &ua, &clientIP)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			actor := audit.ActorFrom(ctx)
			if actor.ClientAddr == "" {
				actor.ClientAddr = clientIP
			}
			if actor.Device == "" {
				actor.Device = audit.ParseDevice(ua)
			}
			if err := audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt: now,
				AccountID: audit.AccountID(accountID),
				Actor: audit.Actor{
					Kind:       audit.ActorBrowser,
					ID:         username,
					SessionID:  sessionID,
					Device:     actor.Device,
					ClientAddr: actor.ClientAddr,
				},
				Action:        "session.sign_out",
				ObjectType:    "session",
				ObjectID:      sessionID,
				DeletedCounts: map[string]int64{"sessions": 1},
			}); err != nil {
				return err
			}
		}
		_, err = audit.PruneTx(ctx, tx, "server_cleanup.prune_sessions", map[string]any{"reason": "expired"},
			map[string]string{"sessions": `DELETE FROM credentials WHERE kind = 'session' AND revoked_at IS NULL AND expires_at < $1 RETURNING account_id`}, now)
		return err
	})
}

// RevokeSession ends one browser session of accountID by its non-secret UUID.
func (s *Store) RevokeSession(ctx context.Context, accountID int64, sessionID string) error {
	if !workflowKeyUUIDRe.MatchString(sessionID) {
		return ErrNoSuchSession
	}
	now := s.Now()
	return pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		var ua string
		err := tx.QueryRow(ctx, `DELETE FROM credentials WHERE account_id = $1 AND id = $2::uuid AND kind = 'session' RETURNING state->>'user_agent'`, accountID, sessionID).Scan(&ua)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoSuchSession
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     now,
			AccountID:     audit.AccountID(accountID),
			Action:        "session.revoke",
			ObjectType:    "session",
			ObjectID:      sessionID,
			Summary:       map[string]any{"target_device": audit.ParseDevice(ua)},
			DeletedCounts: map[string]int64{"sessions": 1},
		})
	})
}

// Enrollment is a host asking to join an account. Code is shown to a person, who enters it
// while signed in; Secret stays on the host, which collects its key with it.
type Enrollment struct {
	ID        string    `json:"id"`
	Host      string    `json:"host"`
	Code      string    `json:"code"`
	Secret    string    `json:"secret"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// codeAlphabet is Crockford's base 32: no I, L, O or U to misread.
const codeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newCode() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	var out strings.Builder
	for i, c := range b {
		if i == 4 {
			out.WriteByte('-')
		}
		out.WriteByte(codeAlphabet[int(c)%32])
	}
	return out.String()
}

// normalizeCode reads a code as typed: any case, dashes and spaces anywhere, O for 0, I and L for 1.
func normalizeCode(code string) string {
	code = strings.Map(func(r rune) rune {
		switch r {
		case '-', ' ', '\t':
			return -1
		}
		return r
	}, strings.ToUpper(code))
	code = strings.NewReplacer("O", "0", "I", "1", "L", "1").Replace(code)
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

func (s *Store) Enroll(ctx context.Context, host string) (Enrollment, error) {
	if !hostclient.ValidName(host) {
		return Enrollment{}, &BadInputError{"bad host name: use lowercase letters, digits, '.', '_' and '-'"}
	}
	now := s.Now()
	e := Enrollment{Host: host, Code: newCode(), Secret: randomToken(), ExpiresAt: now.Add(EnrollmentLife)}
	err := pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM credentials WHERE kind = 'enrollment' AND revoked_at IS NULL AND expires_at < $1", now); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO credentials (kind, host, token_hash, state, created_at, expires_at)
			VALUES ('enrollment', $1, $2, jsonb_build_object('secret', $3::text), $4, $5) RETURNING id`, host, tokenHash(e.Code), sha(e.Secret), now, e.ExpiresAt).Scan(&e.ID)
	})
	return e, err
}

// Claim gives the host waiting with code to a, and returns its name. A host whose name is another
// account's cannot be claimed.
func (s *Store) Claim(ctx context.Context, a Account, code string) (string, error) {
	var host string
	err := pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		var id string
		var claimedBy *int64
		err := tx.QueryRow(ctx, `SELECT id, host, account_id FROM credentials
			WHERE token_hash = $1 AND kind = 'enrollment' AND revoked_at IS NULL AND expires_at > $2 FOR UPDATE`,
			tokenHash(normalizeCode(code)), s.Now()).Scan(&id, &host, &claimedBy)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && claimedBy != nil && *claimedBy != a.ID) {
			return ErrNoSuchCode
		}
		if err != nil {
			return err
		}
		var owner int64
		err = tx.QueryRow(ctx, "SELECT account_id FROM host_keys WHERE host = $1", host).Scan(&owner)
		if err == nil && owner != a.ID {
			return ErrHostTaken
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE credentials SET account_id = $2, state = state || jsonb_build_object('claimed_at', $3::timestamptz) WHERE id = $1", id, a.ID, s.Now()); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  s.Now(),
			AccountID:  audit.AccountID(a.ID),
			Action:     "host.claim",
			ObjectType: "host",
			ObjectID:   host,
			Summary:    map[string]any{"host": host},
		}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.EnrollmentTopic(id))
		return err
	})
	return host, err
}

// Collect is the key for the host that enrolled as id, once claimed: ErrNotClaimed until then. The
// key replaces any the host had, and is handed out once.
func (s *Store) Collect(ctx context.Context, id, secret string) (key, host string, err error) {
	err = pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		var secretHash string
		var account *int64
		err := tx.QueryRow(ctx, `SELECT host, state->>'secret', account_id FROM credentials
			WHERE id::text = $1 AND kind = 'enrollment' AND revoked_at IS NULL AND expires_at > $2 FOR UPDATE`,
			id, s.Now()).Scan(&host, &secretHash, &account)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && subtle.ConstantTimeCompare([]byte(secretHash), []byte(sha(secret))) != 1) {
			return ErrNoSuchEnrollment
		}
		if err != nil {
			return err
		}
		if account == nil {
			return ErrNotClaimed
		}
		var existed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)`, host, *account).Scan(&existed); err != nil {
			return err
		}
		now := s.Now()
		key = "ibk_" + randomToken()
		tag, err := tx.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (host) DO UPDATE SET key_hash = excluded.key_hash, created_at = excluded.created_at, last_used_at = NULL
			WHERE host_keys.account_id = excluded.account_id`, host, *account, sha(key), now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // another account took the name since the claim
			return ErrHostTaken
		}
		if _, err := tx.Exec(ctx, "DELETE FROM credentials WHERE id = $1::uuid", id); err != nil {
			return err
		}
		action := "host_key.create"
		if existed {
			action = "host_key.replace"
		}
		caller := audit.ActorFrom(ctx)
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now,
			AccountID: audit.AccountID(*account),
			Actor: audit.Actor{
				Kind:       audit.ActorHostKey,
				ID:         host,
				ClientAddr: caller.ClientAddr,
			},
			Action:     action,
			ObjectType: "host_key",
			ObjectID:   host,
			Summary:    map[string]any{"host": host, "replaced": existed},
		})
	})
	if err != nil {
		return "", "", err
	}
	return key, host, nil
}

// HostKey says whether key is host's, and notes its use.
func (s *Store) HostKey(ctx context.Context, host, key string) (bool, error) {
	tag, err := s.p.Exec(ctx, "UPDATE host_keys SET last_used_at = $3 WHERE host = $1 AND key_hash = $2", host, sha(key), s.Now())
	return err == nil && tag.RowsAffected() == 1, err
}

// HostOfKey is the host key is good for, or "" when it is no host's key. It records the key as used.
func (s *Store) HostOfKey(ctx context.Context, key string) (string, error) {
	host, _, err := s.HostIdentity(ctx, key)
	return host, err
}

// HostIdentity authenticates a host and its account in one query, recording use.
func (s *Store) HostIdentity(ctx context.Context, key string) (string, Account, error) {
	if key == "" {
		return "", Account{}, nil
	}
	var host string
	var a Account
	err := s.p.QueryRow(ctx, `UPDATE host_keys k SET last_used_at=$2 FROM accounts a
	WHERE k.key_hash=$1 AND a.id=k.account_id RETURNING k.host,a.id,a.username,a.role_name`, sha(key), s.Now()).Scan(&host, &a.ID, &a.Username, &a.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Account{}, nil
	}
	return host, a, err
}

// Owns says whether host is account id's.
func (s *Store) Owns(ctx context.Context, id int64, host string) (bool, error) {
	var owns bool
	err := s.p.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)", host, id).Scan(&owns)
	return owns, err
}

// RemoveHost takes host from account id, with everything it reported: its key stops working,
// its broker lease host entry and live leases end, and the host asks to join again. Its name is
// free for any account. Audit rows are written in the same transaction and survive removal.
func (s *Store) RemoveHost(ctx context.Context, id int64, host string) error {
	now := s.Now()
	return pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM host_keys WHERE host = $1 AND account_id = $2", host, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNoSuchHost
		}
		var transcripts, transcriptEntries, agents, workspaces, commands, schedules int64
		if err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM transcripts WHERE host = $1),
			(SELECT count(*) FROM transcript_entries WHERE host = $1),
			(SELECT count(*) FROM agents WHERE host = $1),
			(SELECT count(*) FROM workspaces WHERE host = $1),
			(SELECT count(*) FROM commands WHERE host = $1),
			coalesce((SELECT jsonb_array_length(engine_schedules) FROM hosts WHERE name = $1), 0)`, host).
			Scan(&transcripts, &transcriptEntries, &agents, &workspaces, &commands, &schedules); err != nil {
			return err
		}
		brokerTag, err := tx.Exec(ctx, `DELETE FROM broker_lease_hosts WHERE account_id = $1 AND host = $2`, id, host)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $3, revoke_reason = 'policy'
			WHERE account_id = $1 AND host = $2 AND revoked_at IS NULL`, id, host, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = $3, revoke_reason = 'policy'
			WHERE account_id = $1 AND host = $2 AND kind = 'host_pdw' AND revoked_at IS NULL`, id, host, now); err != nil {
			return err
		}
		if err := fleet.Forget(ctx, tx, host); err != nil {
			return err
		}
		counts := map[string]int64{
			"transcripts":        transcripts,
			"transcript_entries": transcriptEntries,
			"agents":             agents,
			"workspaces":         workspaces,
			"commands":           commands,
			"schedules":          schedules,
			"host_keys":          1,
			"broker_lease_hosts": brokerTag.RowsAffected(),
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(id),
			Action:     "host.remove",
			ObjectType: "host",
			ObjectID:   host,
			Summary: map[string]any{
				"host":                      host,
				"saved_chats":               transcripts,
				"broker_lease_host_removed": brokerTag.RowsAffected() > 0,
			},
			DeletedCounts: counts,
		}); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     now,
			AccountID:     audit.AccountID(id),
			Action:        "host_key.revoke",
			ObjectType:    "host_key",
			ObjectID:      host,
			Summary:       map[string]any{"host": host, "reason": "host_removed"},
			DeletedCounts: map[string]int64{"host_keys": 1},
		})
	})
}
