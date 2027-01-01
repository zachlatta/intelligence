// Package runcreds mints and checks V2 run credentials: the irt_ root a run's container holds, and the igt_ gateway tokens derived from it or scoped to a host.
//
// Tokens are opaque: 256 random bits, of which only the SHA-256 is stored (run_credentials,
// derived_credentials). A root is bound to its account, run, host, container and
// generation, and expires when idle (no heartbeat for its idle timeout) and at a hard expiry (at
// most 24 hours). Revoking a root revokes everything derived from it, in the database (see the
// run_credentials_revoke_cascade trigger), which also tells the gateway (NOTIFY
// run_credential_revoked). A run that ends revokes its roots.
//
// Nothing here logs, and no error carries a token.
package runcreds

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agenttext"
	auditlog "github.com/zachlatta/intelligence/internal/audit"
)

// Limits and defaults.
const (
	DefaultIdleTimeout = 30 * time.Minute
	MaxHardTTL         = 24 * time.Hour
	ShellLostAfter     = 24 * time.Hour            // a shell session ends this long after its host's last word
	MaxGateTTL         = 2 * time.Minute           // a routine gate's root: its command has 30 seconds
	DefaultHostTTL     = 24 * time.Hour            // a host-scoped igt_ from a host key
	DefaultClientTTL   = 365 * 24 * time.Hour      // a client gateway token, unless asked
	MaxClientTTL       = 10 * 365 * 24 * time.Hour // the longest a client gateway token lasts
	maxClientNameLen   = 100
	maxNames           = 32 // providers or routes on one gateway token
	maxNameLen         = 128
	maxContainerIDLen  = 128
)

// DefaultCapTokens is a gateway token's cap when none is asked for, the workflow has no higher
// baseline, and the Store sets none: tokens of every kind (cache reads included).
const DefaultCapTokens int64 = 100_000_000

// Refusals. None carries a token or a hash.
var (
	ErrInvalid         = errors.New("run credential not recognised")
	ErrRevoked         = errors.New("run credential revoked")
	ErrSuspended       = errors.New("run credential suspended")
	ErrExpired         = errors.New("run credential expired")
	ErrWrongHost       = errors.New("run credential belongs to another host")
	ErrWrongContainer  = errors.New("run credential belongs to another container")
	ErrWrongRun        = errors.New("run credential belongs to another run")
	ErrNotFound        = errors.New("no such run for this account")
	ErrNotPlaced       = errors.New("the run is not placed on this host")
	ErrAgentUnknown    = errors.New("the bot turn's agent is not known yet")
	ErrWrongAgent      = errors.New("the bot turn is another agent's")
	ErrEnded           = errors.New("the run has ended")
	ErrNotContainer    = errors.New("the run does not run in a container")
	ErrStaleGeneration = errors.New("a newer container generation holds this run's credential")
	ErrKilled          = errors.New("this container's credential was revoked; start a new generation")
	ErrBadRequest      = errors.New("bad credential request")
	ErrGatewayRevoked  = errors.New("the run's gateway access was revoked: no new gateway token")
)

// Owner is what a root credential belongs to: one workflow run, one turn of a container bot
// (README, Bots: V2 container turns), one container merge train, one routine gate of a container
// bot (GateID: its bot_gate_run command's id), or one shell session (shell_sessions). Exactly one is set.
type Owner struct {
	RunID     string
	BotTurnID string
	TrainID   string
	GateID    string
	ShellID   string
}

func (o Owner) valid() bool {
	n := 0
	if o.RunID != "" {
		n++
	}
	if o.BotTurnID != "" {
		n++
	}
	if o.TrainID != "" {
		n++
	}
	if o.GateID != "" {
		n++
	}
	if o.ShellID != "" {
		n++
	}
	return n == 1
}

// ok is whether o names a well-formed id: a malformed one is no such run, not a cast error.
func (o Owner) ok() bool {
	switch {
	case o.RunID != "":
		return isUUID(o.RunID)
	case o.BotTurnID != "":
		return isUUID(o.BotTurnID)
	case o.TrainID != "":
		return isUUID(o.TrainID)
	case o.GateID != "":
		return isUUID(o.GateID)
	case o.ShellID != "":
		return isUUID(o.ShellID)
	default:
		return false
	}
}

// column is the run_credentials column o's id is in, and the id.
func (o Owner) column() (string, string) {
	switch {
	case o.BotTurnID != "":
		return "bot_turn_id", o.BotTurnID
	case o.TrainID != "":
		return "train_id", o.TrainID
	case o.GateID != "":
		return "gate_command_id", o.GateID
	case o.ShellID != "":
		return "shell_id", o.ShellID
	default:
		return "run_id", o.RunID
	}
}

// matches is whether a binding's owner o (zero: any) allows got.
func (o Owner) matches(got Owner) bool {
	return o == Owner{} || o == got
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// Credential is a run credential's record, never its token.
type Credential struct {
	ID            string
	AccountID     int64
	Owner         Owner
	Host          string
	ContainerID   string
	Generation    int
	Scopes        []string
	CreatedAt     time.Time
	HardExpiresAt time.Time
	IdleTimeout   time.Duration
}

// Binding is who presents a root: the host (from its host key), the container (from the socket
// it came through) and, when the route names one, the run.
type Binding struct {
	Host        string
	ContainerID string
	Owner       Owner // zero: any
}

// MintRequest is a host agent's request for a container's root credential.
type MintRequest struct {
	AccountID   int64
	Host        string // the caller's host, from its host key
	Owner       Owner
	ContainerID string
	Generation  int
	ImageDigest string // required for a personal box epoch
	Scopes      []string
	IdleTimeout time.Duration // zero: DefaultIdleTimeout
	HardTTL     time.Duration // zero or over MaxHardTTL: MaxHardTTL
}

// GatewaySpec is what an igt_ may do: call these providers, use these secret-injection routes,
// and spend up to BudgetUSD (nil: no budget set) and CapTokens tokens through the gateway (zero:
// the default, see MintGateway). TTL zero: until its root's hard expiry (derived) or
// DefaultHostTTL (host-scoped).
type GatewaySpec struct {
	Providers []string
	Routes    []string
	BudgetUSD *float64
	CapTokens int64
	TTL       time.Duration
	// AgentID is, for a Paseo bot turn's token with the pdw route, the agent the host saw asking.
	AgentID string
}

// Gateway is a gateway token's record, never its token.
type Gateway struct {
	ID              string
	AccountID       int64
	RunCredentialID string // "": host-scoped
	Host            string
	Providers       []string
	Routes          []string
	BudgetUSD       *float64
	CapTokens       int64  // the most tokens its scope may use through the gateway
	CapSource       string // requested, workflow_median, default, or "" (no cap)
	ExpiresAt       time.Time
	Name            string // a client gateway token's name; "" for every other
	BotTurnID       string // "": not a Paseo bot-turn gateway token
}

// ClientProviders are the providers a client gateway token may call: model APIs only, never a
// secret-injection route.
var ClientProviders = []string{"antigravity", "claude", "codex"}

// ClientGatewaySpec is a signed-in user's request for a client gateway token: a named, long-lived
// host-scoped igt_ for an interactive client (T3 Code's Claude and Codex instances) on one of the
// account's hosts. CapTokens zero is no cap; BudgetUSD nil is none set; TTL zero is
// DefaultClientTTL, and over MaxClientTTL is MaxClientTTL.
type ClientGatewaySpec struct {
	Name      string
	Host      string
	Providers []string
	BudgetUSD *float64
	CapTokens int64
	TTL       time.Duration
}

// Cap sources: where a gateway token's cap came from.
const (
	CapRequested      = "requested"
	CapWorkflowMedian = "workflow_median"
	CapDefault        = "default"
)

// Store mints, checks and revokes run credentials, as the database owner.
type Store struct {
	DB  *pgxpool.Pool
	Now func() time.Time // nil: time.Now
	// DefaultCapTokens is a gateway token's cap when none is asked for and its workflow has no
	// higher baseline (zero: the package's DefaultCapTokens).
	DefaultCapTokens int64
}

func (s *Store) defaultCap() int64 {
	if s.DefaultCapTokens > 0 {
		return s.DefaultCapTokens
	}
	return DefaultCapTokens
}

// now is the time to the microsecond, as Postgres keeps it, so what Mint returns equals what is
// read back.
func (s *Store) now() time.Time {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	return now().UTC().Truncate(time.Microsecond)
}

// Mint issues a root for the container in r. The run must be the account's, placed on
// r.Host, not ended, and on the container runtime. A gate's lasts at most
// MaxGateTTL. A newer generation replaces (revokes) the live
// credential; the same container and generation renews it; anything older, or another container at
// the same generation, is refused.
func (s *Store) Mint(ctx context.Context, r MintRequest) (Secret, Credential, error) {
	if !r.Owner.valid() || r.Host == "" || r.ContainerID == "" || len(r.ContainerID) > maxContainerIDLen ||
		strings.ContainsAny(r.ContainerID, " \t\r\n") || r.Generation < 0 || r.IdleTimeout < 0 || r.HardTTL < 0 {
		return Secret{}, Credential{}, ErrBadRequest
	}
	if !r.Owner.ok() {
		return Secret{}, Credential{}, ErrNotFound
	}
	scopes, err := names(r.Scopes)
	if err != nil {
		return Secret{}, Credential{}, err
	}
	idle := r.IdleTimeout
	if idle == 0 {
		idle = DefaultIdleTimeout
	}
	ttl := r.HardTTL
	if ttl == 0 || ttl > MaxHardTTL {
		ttl = MaxHardTTL
	}
	if r.Owner.GateID != "" {
		ttl = min(ttl, MaxGateTTL)
	}
	if idle > ttl {
		idle = ttl
	}
	var (
		tok  Secret
		cred Credential
	)
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		col, owner := r.Owner.column()
		var host, runtime string
		var gateBot *string
		if col == "gate_command_id" {
			var err error
			if gateBot, err = placedGate(ctx, tx, r.AccountID, r.Host, owner); err != nil {
				return err
			}
		} else if col == "shell_id" {
			var ended, bound bool
			// Locking the session serializes mints for it.
			err := tx.QueryRow(ctx, `SELECT e.host, e.ended_at IS NOT NULL, e.box_id IS NULL OR EXISTS (
 SELECT FROM boxes b JOIN box_containers c ON c.box_id=b.id JOIN box_placements p ON p.box_id=b.id
 WHERE b.id=e.box_id AND b.account_id=e.account_id AND b.owner_kind='personal' AND b.phase IN ('starting','running')
 AND b.generation=e.generation AND c.generation=e.generation AND e.generation=$3
 AND c.container_id=$4 AND c.host=e.host AND p.host=e.host AND p.lost_at IS NULL
 AND EXISTS(SELECT FROM hosts h JOIN host_keys k ON k.host=h.name
 WHERE h.name=e.host AND k.account_id=e.account_id AND h.stream_id IS NOT NULL AND h.last_seen>$6
 AND NOT h.ephemeral AND h.archived_at IS NULL AND h.lifecycle NOT IN ('retired','lost')
 AND NOT EXISTS (SELECT FROM devbox_instances d WHERE d.host_name=h.name))
 AND b.image=e.image AND $5::text<>'' AND split_part(e.image,'@',2)=$5)
 FROM shell_sessions e WHERE e.id = $1::uuid AND e.account_id = $2 FOR UPDATE`,
				owner, r.AccountID, r.Generation, r.ContainerID, r.ImageDigest, s.now().Add(-time.Minute)).Scan(&host, &ended, &bound)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return ErrNotFound
			case err != nil:
				return err
			case host != r.Host:
				return ErrNotPlaced
			case ended:
				return ErrEnded
			case !bound:
				return ErrNotPlaced
			}
		} else if col == "train_id" {
			var state string
			// Locking the merge train serializes mints for it.
			err := tx.QueryRow(ctx, `SELECT host, state, runtime FROM repo_merge_trains WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`,
				owner, r.AccountID).Scan(&host, &state, &runtime)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return ErrNotFound
			case err != nil:
				return err
			case host != r.Host:
				return ErrNotPlaced
			case state != "releasing" && state != "merging":
				return ErrEnded
			case runtime != "container":
				return ErrNotContainer
			}
		} else {
			ended := []string{"succeeded", "failed", "canceled"}
			var status string
			// Locking the run (or bot turn) serializes mints for it.
			table := "workflow_runs"
			if col == "bot_turn_id" {
				table = "bot_turns"
			}
			err := tx.QueryRow(ctx, `SELECT host, status, runtime FROM `+table+` WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`,
				owner, r.AccountID).Scan(&host, &status, &runtime)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return ErrNotFound
			case err != nil:
				return err
			case host != r.Host:
				return ErrNotPlaced
			case slices.Contains(ended, status):
				return ErrEnded
			case runtime != "container":
				return ErrNotContainer
			}
		}
		// A workflow that adopted a box can mint only for its active
		// placement. The run lock above also serializes box transitions.
		if col == "run_id" {
			var allowed bool
			err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM boxes WHERE run_id=$1) OR EXISTS(
 SELECT FROM boxes b JOIN box_containers c ON c.box_id=b.id JOIN box_placements p ON p.box_id=b.id
 JOIN workflow_runs r ON r.id=b.run_id
 WHERE b.run_id=$1 AND b.account_id=$2 AND b.phase IN ('starting','running')
 AND r.status IN ('starting','running') AND p.host=$3 AND p.lost_at IS NULL
 AND c.host=$3 AND c.container_id=$4 AND b.generation=$5 AND c.generation=$5
 AND $6::text<>'' AND split_part(b.image,'@',2)=$6)`, owner, r.AccountID, r.Host, r.ContainerID, r.Generation, r.ImageDigest).Scan(&allowed)
			if err != nil {
				return err
			}
			if !allowed {
				return ErrNotPlaced
			}
		}
		now := s.now()
		var (
			lastID, lastContainer, lastReason string
			lastGen                           int
			lastLive                          bool
		)
		err = tx.QueryRow(ctx, `SELECT id::text, container_id, generation, revoked_at IS NULL, revoke_reason
			FROM run_credentials WHERE `+col+` = $1 ORDER BY generation DESC, created_at DESC LIMIT 1`, owner).
			Scan(&lastID, &lastContainer, &lastGen, &lastLive, &lastReason)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			switch {
			case r.Generation < lastGen:
				return ErrStaleGeneration
			case r.Generation == lastGen && r.ContainerID != lastContainer:
				return ErrStaleGeneration
			case r.Generation == lastGen && !lastLive && !slices.Contains([]string{"idle", "ttl", "generation"}, lastReason):
				// Killed (container exit, host_lost, manual, anomaly): only a new generation gets a credential.
				return ErrKilled
			}
			// Whatever is live for the run goes: a newer generation replaces it, the same
			// container renews it.
			reason := "generation"
			if r.Generation == lastGen {
				reason = "ttl"
			}
			if _, err := tx.Exec(ctx, `UPDATE run_credentials SET revoked_at = $2, revoke_reason = $3
				WHERE `+col+` = $1 AND revoked_at IS NULL`, owner, now, reason); err != nil {
				return err
			}
		}
		var hash []byte
		tok, hash = newToken(RunPrefix)
		cred = Credential{AccountID: r.AccountID, Owner: r.Owner, Host: r.Host, ContainerID: r.ContainerID,
			Generation: r.Generation, Scopes: scopes, CreatedAt: now, HardExpiresAt: now.Add(ttl), IdleTimeout: idle}
		if err := tx.QueryRow(ctx, `INSERT INTO run_credentials
			(account_id, run_id, bot_turn_id, train_id, gate_command_id, gate_bot_id, shell_id, host, container_id, generation, token_hash, scopes,
			 created_at, last_used_at, idle_timeout, hard_expires_at)
			VALUES ($1, nullif($2, '')::uuid, nullif($11, '')::uuid, nullif($12, '')::uuid, nullif($13, '')::uuid, $14::uuid, nullif($15, '')::uuid, $3, $4, $5, $6, $7, $8, $8, $9, $10)
			RETURNING id::text`,
			r.AccountID, r.Owner.RunID, r.Host, r.ContainerID, r.Generation, hash, scopes,
			now, idle, cred.HardExpiresAt, r.Owner.BotTurnID, r.Owner.TrainID, r.Owner.GateID, gateBot, r.Owner.ShellID).Scan(&cred.ID); err != nil {
			return err
		}
		return audit(ctx, tx, r.AccountID, "mint", r.Owner.RunID, cred.ID, "", r.Host, r.ContainerID, "", "run credential")
	})
	if err != nil {
		return Secret{}, Credential{}, err
	}
	return tok, cred, nil
}

// placedGate locks the gate command id and returns whose gate it is: a bot_gate_run with a container,
// that host has now, of a live container bot of the account.
func placedGate(ctx context.Context, tx pgx.Tx, account int64, host, id string) (*string, error) {
	var at, status, runtime string
	var contained bool
	var bot *string
	err := tx.QueryRow(ctx, `SELECT c.host, c.status, jsonb_typeof(c.args->'container') IS NOT DISTINCT FROM 'object', b.id::text, b.runtime
		FROM commands c JOIN bots b ON b.id::text = c.args->>'botId' AND b.account_id = $2 AND b.deleted_at IS NULL
		WHERE c.id = $1::uuid AND c.kind = 'bot_gate_run' FOR UPDATE OF c`, id, account).Scan(&at, &status, &contained, &bot, &runtime)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, err
	case at != host:
		return nil, ErrNotPlaced
	case status != "sent" && status != "running":
		return nil, ErrEnded
	case !contained || runtime != "container":
		return nil, ErrNotContainer
	}
	return bot, nil
}

// Authenticate checks a root presented with b. A root past its idle or hard expiry is revoked
// (idle, ttl) as it is refused.
func (s *Store) Authenticate(ctx context.Context, tok string, b Binding) (Credential, error) {
	hash, ok := hashToken(RunPrefix, tok)
	if !ok {
		return Credential{}, ErrInvalid
	}
	var (
		c                  Credential
		lastUsed           time.Time
		revoked, suspended bool
	)
	err := s.DB.QueryRow(ctx, `SELECT id::text, account_id, coalesce(run_id::text, ''), coalesce(bot_turn_id::text, ''), coalesce(train_id::text, ''),
			coalesce(gate_command_id::text, ''), coalesce(shell_id::text, ''), host, container_id, generation, scopes, created_at, hard_expires_at, idle_timeout,
			coalesce(last_used_at, created_at), revoked_at IS NOT NULL, suspended_at IS NOT NULL
		FROM run_credentials WHERE token_hash = $1`, hash).
		Scan(&c.ID, &c.AccountID, &c.Owner.RunID, &c.Owner.BotTurnID, &c.Owner.TrainID, &c.Owner.GateID, &c.Owner.ShellID, &c.Host, &c.ContainerID, &c.Generation, &c.Scopes,
			&c.CreatedAt, &c.HardExpiresAt, &c.IdleTimeout, &lastUsed, &revoked, &suspended)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Credential{}, ErrInvalid
	case err != nil:
		return Credential{}, err
	case b.Host == "" || c.Host != b.Host:
		return Credential{}, ErrWrongHost
	case b.ContainerID == "" || c.ContainerID != b.ContainerID:
		return Credential{}, ErrWrongContainer
	case !b.Owner.matches(c.Owner):
		return Credential{}, ErrWrongRun
	case revoked:
		return Credential{}, ErrRevoked
	case suspended:
		return Credential{}, ErrSuspended
	}
	now := s.now()
	reason := ""
	switch {
	case !now.Before(c.HardExpiresAt):
		reason = "ttl"
	case !now.Before(lastUsed.Add(c.IdleTimeout)):
		reason = "idle"
	}
	if reason != "" {
		if err := s.revokeID(ctx, c.ID, reason); err != nil {
			return Credential{}, err
		}
		return Credential{}, ErrExpired
	}
	return c, nil
}

// Heartbeat records that the host agent still sees the container alive: the idle clock restarts.
func (s *Store) Heartbeat(ctx context.Context, tok string, b Binding) (Credential, error) {
	c, err := s.Authenticate(ctx, tok, b)
	if err != nil {
		return Credential{}, err
	}
	if _, err := s.DB.Exec(ctx, `UPDATE run_credentials SET last_used_at = $2 WHERE id = $1 AND revoked_at IS NULL`,
		c.ID, s.now()); err != nil {
		return Credential{}, err
	}
	return c, nil
}

// hostReasons are what a host agent may give for revoking a credential it holds.
var hostReasons = []string{"container_exit", "manual", "anomaly"}

// Revoke ends a root presented with b, for reason (container_exit, manual or anomaly), and with
// it everything derived from it. A root already revoked or expired is not an error.
func (s *Store) Revoke(ctx context.Context, tok string, b Binding, reason string) error {
	if !slices.Contains(hostReasons, reason) {
		return ErrBadRequest
	}
	c, err := s.Authenticate(ctx, tok, b)
	switch {
	case errors.Is(err, ErrRevoked), errors.Is(err, ErrExpired):
		return nil
	case errors.Is(err, ErrSuspended):
		// still the holder's: revoke it below
		hash, _ := hashToken(RunPrefix, tok)
		_, err = s.revokeRoot(ctx, reason, `token_hash = $3`, hash)
		return err
	case err != nil:
		return err
	}
	return s.revokeID(ctx, c.ID, reason)
}

// RevokeByID ends the account's root id for reason (manual or anomaly: the run page's "Kill
// credentials"), with everything derived from it.
func (s *Store) RevokeByID(ctx context.Context, accountID int64, id, reason string) error {
	if reason != "manual" && reason != "anomaly" {
		return ErrBadRequest
	}
	if !isUUID(id) {
		return ErrNotFound
	}
	revoked, err := s.revokeRoot(ctx, reason, `id = $3::uuid AND account_id = $4`, id, accountID)
	if err == nil && !revoked {
		var n int
		if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM run_credentials WHERE id = $1::uuid AND account_id = $2`,
			id, accountID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
	}
	return err
}

func (s *Store) revokeID(ctx context.Context, id, reason string) error {
	_, err := s.revokeRoot(ctx, reason, `id = $3`, id)
	return err
}

// revokeRoot revokes the live root where matches (its arguments from $3 on), with a secret_events
// row of who asked, and reports whether there was one.
func (s *Store) revokeRoot(ctx context.Context, reason, where string, args ...any) (bool, error) {
	revoked := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var account int64
		var id, run, host, container string
		err := tx.QueryRow(ctx, `UPDATE run_credentials SET revoked_at = $1, revoke_reason = $2 WHERE revoked_at IS NULL AND `+where+`
			RETURNING account_id, id::text, coalesce(run_id::text, ''), host, container_id`, append([]any{s.now(), reason}, args...)...).
			Scan(&account, &id, &run, &host, &container)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		revoked = true
		return audit(ctx, tx, account, "revoke", run, id, "", host, container, "", "run credential: "+reason)
	})
	return revoked, err
}

// Sweep revokes every live root past its hard expiry (ttl) or idle timeout (idle), and returns
// how many it revoked. Run calls it every minute in the server; Authenticate does the same per root.
func (s *Store) Sweep(ctx context.Context) (int64, error) {
	now := s.now()
	tag, err := s.DB.Exec(ctx, `UPDATE run_credentials
		SET revoked_at = $1,
		    revoke_reason = CASE WHEN hard_expires_at <= $1 THEN 'ttl' ELSE 'idle' END
		WHERE revoked_at IS NULL
		  AND (hard_expires_at <= $1 OR coalesce(last_used_at, created_at) + idle_timeout <= $1)`, now)
	if err != nil {
		return 0, err
	}
	n := tag.RowsAffected()
	// A shell whose host has said nothing for a day is over, and what the owner approved for it with it.
	if err := s.endLostShells(ctx, now); err != nil {
		return n, err
	}
	// Host-scoped gateway tokens have no root to cascade from: they end at their own expiry.
	if _, err := s.DB.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $1, revoke_result = 'already_expired'
		WHERE run_credential_id IS NULL AND kind = 'gateway' AND revoked_at IS NULL AND expires_at <= $1`, now); err != nil {
		return n, err
	}
	return n, nil
}

func (s *Store) endLostShells(ctx context.Context, now time.Time) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE shell_sessions s SET ended_at = $1, end_reason = 'lost'
			WHERE ended_at IS NULL AND created_at <= $2
			  AND NOT EXISTS (SELECT 1 FROM run_credentials c WHERE c.shell_id = s.id AND coalesce(c.last_used_at, c.created_at) > $2)
			RETURNING id::text, account_id, host`, now, now.Add(-ShellLostAfter))
		if err != nil {
			return err
		}
		type lost struct {
			ID      string
			Account int64
			Host    string
		}
		all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lost])
		if err != nil {
			return err
		}
		for _, l := range all {
			if err := auditlog.RecordTx(ctx, tx, auditlog.Entry{CreatedAt: now, AccountID: auditlog.AccountID(l.Account), Action: "shell.end",
				ObjectType: "shell", ObjectID: l.ID, Summary: map[string]any{"host": l.Host, "reason": "lost"}}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Run sweeps every interval (default a minute) until ctx ends, so an idle or hard-expired root is
// revoked, and its derived credentials with it, even when nobody presents it again. logf gets
// sweep errors (nil: dropped); they never carry a token.
func (s *Store) Run(ctx context.Context, every time.Duration, logf func(format string, args ...any)) {
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := s.Sweep(ctx); err != nil && ctx.Err() == nil && logf != nil {
			logf("run credentials: sweep: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// shellRoutes are the secret-injection routes a shell session's gateway token may have.
var shellRoutes = []string{"git", "pdw", "secrets"}

// MintGateway derives an igt_ from the root presented with b. It is bound to the root's host,
// expires no later than the root, and is revoked with it. Its token cap covers the whole run: the
// one asked for, else the larger of the Store's default and three times the median tokens of the
// workflow's succeeded runs (once it has three: workflow_token_baselines), so a workflow's history
// never lowers it below the default. A run whose gateway access was revoked (RevokeRunGateway)
// gets no token. A routine gate's root derives one for PDW alone, and a shell's none to push, land or
// open SSH with (shellRoutes).
func (s *Store) MintGateway(ctx context.Context, tok string, b Binding, spec GatewaySpec) (Secret, Gateway, error) {
	spec, err := spec.clean()
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	root, err := s.Authenticate(ctx, tok, b)
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	if root.Owner.GateID != "" && (len(spec.Providers) > 0 || !slices.Equal(spec.Routes, []string{"pdw"})) {
		return Secret{}, Gateway{}, ErrBadRequest
	}
	if root.Owner.ShellID != "" && slices.ContainsFunc(spec.Routes, func(r string) bool { return !slices.Contains(shellRoutes, r) }) {
		return Secret{}, Gateway{}, ErrBadRequest
	}
	now := s.now()
	exp := root.HardExpiresAt
	if spec.TTL > 0 && now.Add(spec.TTL).Before(exp) {
		exp = now.Add(spec.TTL)
	}
	g := Gateway{AccountID: root.AccountID, RunCredentialID: root.ID, Host: root.Host,
		Providers: spec.Providers, Routes: spec.Routes, BudgetUSD: spec.BudgetUSD, ExpiresAt: exp,
		CapTokens: spec.CapTokens, CapSource: CapRequested}
	if root.Owner.RunID != "" {
		var revoked bool
		var baseline, raised *int64
		if err := s.DB.QueryRow(ctx, `SELECT
				EXISTS (SELECT 1 FROM gateway_revocations WHERE run_id = $1::uuid),
				(SELECT token_cap_tokens FROM workflow_runs WHERE id = $1::uuid),
				(SELECT b.default_cap_tokens FROM workflow_runs r
				   JOIN workflow_token_baselines b ON b.account_id = r.account_id AND b.workflow_id = r.workflow_id
				  WHERE r.id = $1::uuid)`, root.Owner.RunID).Scan(&revoked, &raised, &baseline); err != nil {
			return Secret{}, Gateway{}, err
		}
		if revoked {
			return Secret{}, Gateway{}, ErrGatewayRevoked
		}
		if g.CapTokens == 0 && baseline != nil && *baseline > s.defaultCap() {
			g.CapTokens, g.CapSource = *baseline, CapWorkflowMedian
		}
		if raised != nil && *raised > max(g.CapTokens, s.defaultCap()) { // the run went on after its cap was raised
			g.CapTokens, g.CapSource = *raised, CapRequested
		}
	}
	if g.CapTokens == 0 {
		g.CapTokens, g.CapSource = s.defaultCap(), CapDefault
	}
	sec, err := s.insertGateway(ctx, &g, now, root.Owner.RunID, root.ContainerID)
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	return sec, g, nil
}

// MintHostGateway issues a host-scoped igt_ (no run): usable only from host, within its own
// budget and token cap (the one asked for, else the Store's default), until its expiry. It is the
// V1 canary's gateway bearer.
func (s *Store) MintHostGateway(ctx context.Context, accountID int64, host string, spec GatewaySpec) (Secret, Gateway, error) {
	spec, err := spec.clean()
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	if host == "" {
		return Secret{}, Gateway{}, ErrBadRequest
	}
	ttl := spec.TTL
	if ttl == 0 || ttl > DefaultHostTTL {
		ttl = DefaultHostTTL
	}
	now := s.now()
	g := Gateway{AccountID: accountID, Host: host, Providers: spec.Providers, Routes: spec.Routes,
		BudgetUSD: spec.BudgetUSD, ExpiresAt: now.Add(ttl), CapTokens: spec.CapTokens, CapSource: CapRequested}
	if g.CapTokens == 0 {
		g.CapTokens, g.CapSource = s.defaultCap(), CapDefault
	}
	sec, err := s.insertGateway(ctx, &g, now, "", "")
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	return sec, g, nil
}

// MintBotTurnGateway issues an igt_ bound to a live Paseo bot turn placed on host, so gateway
// requests from that turn carry its bot_id, bot_turn_id and routine_id through the same verified
// token path as container turns. It revokes any still-live Paseo gateway tokens of the finished turns
// that ran in the same folder (the bot's main one, or the lane's own, on this host), never one of another lane's,
// whose agent may have a last call to make; failed and canceled turns revoke immediately, while
// succeeded turns stay live until the folder's next turn mints a token or TTL expires so post-done
// LLM calls succeed and stay attributed.
//
// A token with the pdw route stands for the bot itself in PDW (secretbroker, bot:<slug>), so it is
// PDW's alone and goes only to the turn's own agent: spec.AgentID, the agent the host saw asking,
// must be the one the turn was given to.
func (s *Store) MintBotTurnGateway(ctx context.Context, accountID int64, host, turnID string, spec GatewaySpec) (Secret, Gateway, error) {
	spec, err := spec.clean()
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	if host == "" {
		return Secret{}, Gateway{}, ErrBadRequest
	}
	if !isUUID(turnID) {
		return Secret{}, Gateway{}, ErrNotFound
	}
	var botID, turnHost, status, runtime, agent string
	err = s.DB.QueryRow(ctx, `SELECT bot_id::text, host, status, runtime, agent_id FROM bot_turns WHERE id = $1::uuid AND account_id = $2`,
		turnID, accountID).Scan(&botID, &turnHost, &status, &runtime, &agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return Secret{}, Gateway{}, ErrNotFound
	}
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	if turnHost != host {
		return Secret{}, Gateway{}, ErrNotPlaced
	}
	if runtime != "paseo" {
		return Secret{}, Gateway{}, ErrBadRequest
	}
	if status == "succeeded" || status == "failed" || status == "canceled" {
		return Secret{}, Gateway{}, ErrEnded
	}
	if slices.Contains(spec.Routes, "pdw") {
		// PDW takes what this token does as the bot's own act: only the turn's agent gets one.
		switch {
		case spec.AgentID == "" || len(spec.Providers) > 0 || len(spec.Routes) != 1:
			return Secret{}, Gateway{}, ErrBadRequest
		case agent == "":
			return Secret{}, Gateway{}, ErrAgentUnknown
		case agent != spec.AgentID:
			return Secret{}, Gateway{}, ErrWrongAgent
		}
	}
	ttl := spec.TTL
	if ttl == 0 || ttl > DefaultHostTTL {
		ttl = DefaultHostTTL
	}
	now := s.now()
	// Revoke any still-live Paseo gateway tokens of the finished turns of this turn's folder.
	if _, err := s.DB.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $3, revoke_result = 'ok'
		WHERE bot_turn_id IN (SELECT o.id FROM bot_turns o JOIN bot_turns t ON t.id = $2::uuid
		    WHERE o.bot_id = $1::uuid AND o.id <> t.id AND o.status NOT IN ('starting', 'running')
		      AND o.host = t.host AND o.own_folder = t.own_folder AND (NOT t.own_folder OR o.lane_id = t.lane_id))
		  AND kind = 'gateway' AND revoked_at IS NULL`, botID, turnID, now); err != nil {
		return Secret{}, Gateway{}, err
	}
	g := Gateway{AccountID: accountID, Host: host, Providers: spec.Providers, Routes: spec.Routes,
		BudgetUSD: spec.BudgetUSD, ExpiresAt: now.Add(ttl), CapTokens: spec.CapTokens, CapSource: CapRequested,
		BotTurnID: turnID}
	if g.CapTokens == 0 {
		g.CapTokens, g.CapSource = s.defaultCap(), CapDefault
	}
	sec, err := s.insertGateway(ctx, &g, now, "", "")
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	return sec, g, nil
}

// ValidClientName reports whether name, trimmed, can name a client gateway token: one line of at
// most 100 bytes with no control characters, and nothing agent text refuses.
func ValidClientName(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && len(name) <= maxClientNameLen &&
		!strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) && agenttext.Validate(name) == nil
}

// MintClientGateway issues a client gateway token: a host-scoped igt_ bound to spec.Host, which
// must be one of the account's hosts (else ErrNotFound), for model providers only (ClientProviders),
// named, lasting a year unless asked (at most MaxClientTTL), and with no token cap unless one is
// asked for: an interactive client's use has no workflow baseline, and a default cap would cut it
// off with no warning. It is revoked like any gateway token (RevokeGateway).
func (s *Store) MintClientGateway(ctx context.Context, accountID int64, spec ClientGatewaySpec) (Secret, Gateway, error) {
	name := strings.TrimSpace(spec.Name)
	if !ValidClientName(name) || spec.Host == "" {
		return Secret{}, Gateway{}, ErrBadRequest
	}
	gs, err := GatewaySpec{Providers: spec.Providers, BudgetUSD: spec.BudgetUSD, CapTokens: spec.CapTokens, TTL: spec.TTL}.clean()
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	for _, p := range gs.Providers {
		if !slices.Contains(ClientProviders, p) {
			return Secret{}, Gateway{}, ErrBadRequest
		}
	}
	var enrolled bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE account_id = $1 AND host = $2)`,
		accountID, spec.Host).Scan(&enrolled); err != nil {
		return Secret{}, Gateway{}, err
	}
	if !enrolled {
		return Secret{}, Gateway{}, ErrNotFound
	}
	ttl := gs.TTL
	if ttl == 0 {
		ttl = DefaultClientTTL
	}
	ttl = min(ttl, MaxClientTTL)
	now := s.now()
	g := Gateway{AccountID: accountID, Host: spec.Host, Providers: gs.Providers, Routes: []string{}, BudgetUSD: gs.BudgetUSD,
		ExpiresAt: now.Add(ttl), Name: name}
	if gs.CapTokens > 0 {
		g.CapTokens, g.CapSource = gs.CapTokens, CapRequested
	}
	sec, err := s.insertGateway(ctx, &g, now, "", "")
	if err != nil {
		return Secret{}, Gateway{}, err
	}
	return sec, g, nil
}

// RevokeGateway ends the account's gateway token id.
func (s *Store) RevokeGateway(ctx context.Context, accountID int64, id string) error {
	return s.revokeGateway(ctx, accountID, "", id)
}

// RevokeHostGatewaysTx revokes every live gateway token bound to host (a devbox's teardown,
// provisioning failure, or replacement before re-minting on resume). The run_credential_revoked
// trigger notifies the gateway.
func RevokeHostGatewaysTx(ctx context.Context, tx pgx.Tx, host string, now time.Time) (int64, error) {
	if host == "" {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $2, revoke_result = 'ok'
		WHERE host = $1 AND kind = 'gateway' AND revoked_at IS NULL`, host, now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// RevokeHostGateway ends the account's gateway token id only if it is bound to host: a host's own
// teardown of its gateway bearer (host-scoped, or derived from one of its runs' roots). Another
// host's token is ErrNotFound.
func (s *Store) RevokeHostGateway(ctx context.Context, accountID int64, host, id string) error {
	if host == "" {
		return ErrNotFound
	}
	return s.revokeGateway(ctx, accountID, host, id)
}

// revokeGateway revokes a live gateway token of the account; host, if not empty, must be its host.
// The run_credential_revoked trigger tells the gateway.
func (s *Store) revokeGateway(ctx context.Context, accountID int64, host, id string) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	now := s.now()
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var tokHost string
		var clientName *string
		err := tx.QueryRow(ctx, `UPDATE derived_credentials SET revoked_at = $3, revoke_result = 'ok'
			WHERE id = $1::uuid AND account_id = $2 AND kind = 'gateway' AND revoked_at IS NULL
			  AND ($4 = '' OR host = $4)
			RETURNING host, client_name`, id, accountID, now, host).Scan(&tokHost, &clientName)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if clientName != nil && *clientName != "" {
			return auditlog.RecordTx(ctx, tx, auditlog.Entry{
				CreatedAt:  now,
				AccountID:  auditlog.AccountID(accountID),
				Action:     "gateway_token.revoke",
				ObjectType: "gateway_token",
				ObjectID:   id,
				Summary:    map[string]any{"name": *clientName, "host": tokHost},
			})
		}
		return audit(ctx, tx, accountID, "revoke", "", "", id, tokHost, "", "", "gateway token: revoked by its host or owner")
	})
}

// RevokeRunGateway is the account's gateway kill switch for a run: every live gateway token of
// the run is revoked (the gateway refuses new requests within a second or so, by NOTIFY
// run_credential_revoked), the revocation is recorded in gateway_revocations, and no new gateway
// token is minted for the run after it. hard also tells the gateway (NOTIFY cut:<id>, for every
// gateway token the run ever had) to cut the run's streams in flight; otherwise they finish. It
// returns how many live tokens it revoked. The run's root is untouched.
func (s *Store) RevokeRunGateway(ctx context.Context, accountID int64, runID string, hard bool) (int, error) {
	if !isUUID(runID) {
		return 0, ErrNotFound
	}
	var n int
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var found bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE id = $1::uuid AND account_id = $2)`,
			runID, accountID).Scan(&found); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		now := s.now()
		rows, err := tx.Query(ctx, `UPDATE derived_credentials d SET revoked_at = $3, revoke_result = 'ok'
			FROM run_credentials r
			WHERE d.run_credential_id = r.id AND r.run_id = $1::uuid AND r.account_id = $2
			  AND d.kind = 'gateway' AND d.revoked_at IS NULL
			RETURNING d.id::text, d.host`, runID, accountID, now)
		if err != nil {
			return err
		}
		type revoked struct{ id, host string }
		ids, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (revoked, error) {
			var v revoked
			return v, r.Scan(&v.id, &v.host)
		})
		if err != nil {
			return err
		}
		n = len(ids)
		for _, v := range ids {
			if err := audit(ctx, tx, accountID, "revoke", runID, "", v.id, v.host, "", "", "gateway token: run gateway revoke"); err != nil {
				return err
			}
		}
		if hard {
			if _, err := tx.Exec(ctx, `SELECT pg_notify('run_credential_revoked', 'cut:' || d.id::text)
				FROM derived_credentials d JOIN run_credentials r ON r.id = d.run_credential_id
				WHERE r.run_id = $1::uuid AND d.kind = 'gateway'`, runID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO gateway_revocations (account_id, run_id, hard, credentials, revoked_at)
			VALUES ($1, $2::uuid, $3, $4, $5)`, accountID, runID, hard, n, now)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) insertGateway(ctx context.Context, g *Gateway, now time.Time, runID, container string) (Secret, error) {
	sec, hash := newToken(GatewayPrefix)
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO derived_credentials
			(account_id, run_credential_id, kind, host, token_hash, delivery, providers, routes, budget_usd, minted_at, expires_at,
			 cap_tokens, cap_source, client_name, bot_turn_id)
			VALUES ($1, nullif($2, '')::uuid, 'gateway', $3, $4, 'exec_env', $5, $6, $7, $8, $9, nullif($10::bigint, 0), $11, nullif($12, ''), nullif($13, '')::uuid)
			RETURNING id::text`,
			g.AccountID, g.RunCredentialID, g.Host, hash, g.Providers, g.Routes, g.BudgetUSD, now, g.ExpiresAt,
			g.CapTokens, g.CapSource, g.Name, g.BotTurnID).Scan(&g.ID); err != nil {
			return err
		}
		detail := "gateway token"
		if g.Name != "" {
			detail = "client gateway token"
		} else if g.BotTurnID != "" {
			detail = "bot turn gateway token"
		}
		if err := audit(ctx, tx, g.AccountID, "mint", runID, g.RunCredentialID, g.ID, g.Host, container, "exec_env", detail); err != nil {
			return err
		}
		if g.Name != "" {
			summary := map[string]any{
				"name":       g.Name,
				"host":       g.Host,
				"providers":  g.Providers,
				"expires_at": g.ExpiresAt,
			}
			if g.CapTokens > 0 {
				summary["cap_tokens"] = g.CapTokens
			}
			if g.BudgetUSD != nil {
				summary["budget_usd"] = *g.BudgetUSD
			}
			return auditlog.RecordTx(ctx, tx, auditlog.Entry{
				CreatedAt:  now,
				AccountID:  auditlog.AccountID(g.AccountID),
				Action:     "gateway_token.create",
				ObjectType: "gateway_token",
				ObjectID:   g.ID,
				Summary:    summary,
			})
		}
		return nil
	})
	if err != nil {
		return Secret{}, err
	}
	return sec, nil
}

func (spec GatewaySpec) clean() (GatewaySpec, error) {
	var err error
	if spec.Providers, err = names(spec.Providers); err != nil {
		return spec, err
	}
	if spec.Routes, err = names(spec.Routes); err != nil {
		return spec, err
	}
	if len(spec.Providers)+len(spec.Routes) == 0 || spec.TTL < 0 || spec.BudgetUSD != nil && *spec.BudgetUSD < 0 || spec.CapTokens < 0 {
		return spec, ErrBadRequest
	}
	return spec, nil
}

// names is a sorted, de-duplicated copy of in, refusing blank, long or odd names.
func names(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, n := range in {
		if n == "" || len(n) > maxNameLen || strings.ContainsFunc(n, func(r rune) bool {
			return r <= ' ' || r == ',' || r == '{' || r == '}' || r == '"' || r > '~'
		}) || agenttext.Validate(n) != nil {
			return nil, ErrBadRequest // the name is not echoed: it may be anything, even a token
		}
		out = append(out, n)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxNames {
		return nil, ErrBadRequest
	}
	return out, nil
}

// audit appends a secret_events row: by id and name, never a value. host is the credential's; who
// asked is the request's caller.
func audit(ctx context.Context, tx pgx.Tx, account int64, kind, runID, rootID, derivedID, host, container, delivery, detail string) error {
	_, err := tx.Exec(ctx, `INSERT INTO secret_events
		(account_id, kind, run_id, run_credential_id, derived_credential_id, host, container_id, delivery, detail, caller)
		VALUES ($1, $2, nullif($3, '')::uuid, nullif($4, '')::uuid, nullif($5, '')::uuid, $6, $7, $8, $9, $10)`,
		account, kind, runID, rootID, derivedID, host, container, delivery, detail, auditlog.Caller(ctx))
	return err
}
