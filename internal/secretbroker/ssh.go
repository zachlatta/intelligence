package secretbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/sshaccess"
)

// SSHCARoot is the sealed root that holds the account's SSH user CA: an OpenSSH private key
// (`intelligence secret-broker put-root -account N -name ssh_user_ca < ca_key`). Targets trust its
// public half (TrustedUserCAKeys); the broker signs each session's certificate with it.
const SSHCARoot = "ssh_user_ca"

// SSHRoute is the gateway token route a run needs for SSH sessions.
const SSHRoute = "ssh"

// sshSkew is how far before now a certificate starts, for a target whose clock runs behind.
const sshSkew = 30 * time.Second

// SSHRequest is the gateway's request for one session's certificate, for the run its gateway
// token was derived from. Command is the agent's command, as it asked.
type SSHRequest struct {
	GatewayToken string `json:"gateway_token"`
	Host         string `json:"host"`
	Target       string `json:"target"`
	Command      string `json:"command"`
}

// SSHSession is what the gateway needs for one session: where, as whom, the pinned host keys,
// the exact remote command (sshaccess.Wrap's, which the certificate forces) and the session's
// key and certificate, which never leave the gateway's memory.
type SSHSession struct {
	GrantID      string
	TargetID     string
	RunID        string
	AccountID    int64
	CredentialID string
	Addr         string
	Login        string
	HostKeys     []string
	Command      string
	// Pinned: the grant pins exactly this command (else it pins none).
	Pinned    bool
	ExpiresAt time.Time
	Key       sshaccess.Minted
}

// sshGrant is a live grant's row, with its target's.
type sshGrant struct {
	id, targetID, address, login, principal string
	command                                 *string
	port                                    int
	hostKeys                                []string
	expiresAt                               time.Time
	maxSession                              time.Duration
}

// SSHSession signs one session's certificate for a run's gateway token: the token must be live,
// used from its host, derived from a live run credential and allow the ssh route, and the run
// must hold a live grant for the target (pinned to this command, or to none). The certificate is
// valid from now until the grant, the run credential or the target's longest session ends,
// whichever is first, and forces the wrapped command. It is a derived_credentials row (ssh_cert,
// the grant as upstream_ref) with a mint event; a refusal is a deny event.
func (b *Broker) SSHSession(ctx context.Context, req SSHRequest) (SSHSession, error) {
	hash, ok := runcreds.HashGatewayToken(req.GatewayToken)
	if !ok || req.Host == "" {
		return SSHSession{}, ErrUnauthorized
	}
	if !sshaccess.ValidTargetName(req.Target) || req.Command == "" || len(req.Command) > sshaccess.MaxCommand ||
		strings.ContainsRune(req.Command, 0) {
		return SSHSession{}, ErrBadRequest
	}
	rt, routes, err := b.gatewayRoot(ctx, hash, req.Host)
	if err != nil {
		return SSHSession{}, err
	}
	name := "ssh:" + req.Target
	deny := func(reason string) (SSHSession, error) {
		denied := &DeniedError{Reason: reason}
		_ = b.audit(ctx, b.DB, event{account: rt.AccountID, kind: "deny", root: rt, name: name, delivery: "proxy", detail: reason})
		return SSHSession{}, denied
	}
	if !slices.Contains(routes, SSHRoute) {
		return deny("the gateway token does not allow the ssh route")
	}
	now := b.now()
	g, err := b.liveSSHGrant(ctx, rt, req.Target, req.Command, now)
	if errors.Is(err, pgx.ErrNoRows) {
		return deny("the run holds no live SSH grant for " + req.Target + " that allows this command")
	}
	if err != nil {
		return SSHSession{}, err
	}
	caPEM, err := b.Root(ctx, rt.AccountID, SSHCARoot)
	if errors.Is(err, ErrNotFound) {
		return SSHSession{}, ErrEngine
	}
	if err != nil {
		return SSHSession{}, err
	}
	ca, err := ssh.ParsePrivateKey([]byte(caPEM.Reveal()))
	if err != nil {
		return SSHSession{}, fmt.Errorf("%w: the sealed SSH user CA is not an OpenSSH private key", ErrEngine)
	}
	end := g.expiresAt
	if rt.HardExpiresAt.Before(end) {
		end = rt.HardExpiresAt
	}
	if lim := now.Add(g.maxSession); lim.Before(end) {
		end = lim
	}
	end = end.Truncate(time.Second) // a certificate counts whole seconds
	if !end.After(now) {
		return deny("the grant for " + req.Target + " has no time left")
	}
	command := sshaccess.Wrap(req.Command, end.Sub(now))
	key, err := sshaccess.Mint(ca, sshaccess.CertSpec{Login: g.login, Principal: g.principal, RunID: rt.Owner.RunID, GrantID: g.id,
		Target: req.Target, Command: command, ValidAfter: now.Add(-sshSkew), ValidBefore: end})
	if err != nil {
		return SSHSession{}, err
	}
	var credID string
	err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO derived_credentials
				(account_id, run_credential_id, kind, host, upstream_ref, delivery, minted_at, expires_at)
			VALUES ($1, $2::uuid, 'ssh_cert', $3, $4, 'proxy', $5, $6) RETURNING id::text`,
			rt.AccountID, rt.ID, rt.Host, g.id, now, end).Scan(&credID); err != nil {
			return err
		}
		return b.audit(ctx, tx, event{account: rt.AccountID, kind: "mint", root: rt, derived: credID, name: name, delivery: "proxy",
			detail: "session certificate serial " + strconv.FormatUint(key.Cert.Serial, 10) + " for " + g.login + "@" + req.Target})
	})
	if err != nil {
		return SSHSession{}, err
	}
	return SSHSession{GrantID: g.id, TargetID: g.targetID, RunID: rt.Owner.RunID, AccountID: rt.AccountID, CredentialID: credID,
		Addr: joinHostPort(g.address, g.port), Login: g.login, HostKeys: g.hostKeys, Command: command, Pinned: g.command != nil,
		ExpiresAt: end, Key: key}, nil
}

func joinHostPort(host string, port int) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + strconv.Itoa(port)
	}
	return host + ":" + strconv.Itoa(port)
}

// liveSSHGrant is the run's live grant for target that allows command: one pinned to exactly
// command first, else one that pins none.
func (b *Broker) liveSSHGrant(ctx context.Context, rt root, target, command string, now time.Time) (sshGrant, error) {
	var g sshGrant
	err := b.DB.QueryRow(ctx, `SELECT g.id::text, t.id::text, t.address, t.port, t.login, t.principal, t.host_keys,
			g.command, g.expires_at, t.max_session
		FROM ssh_grants g
		JOIN ssh_targets t ON t.id = g.target_id
		JOIN workflow_runs r ON r.id = g.run_id
		WHERE g.account_id = $1 AND g.run_id = $2::uuid AND t.account_id = $1 AND t.name = $3
		  AND t.disabled_at IS NULL AND g.revoked_at IS NULL AND g.expires_at > $4
		  AND r.status NOT IN ('succeeded', 'failed', 'canceled')
		  AND (g.command IS NULL OR g.command = $5)
		ORDER BY g.command IS NULL, g.expires_at DESC
		LIMIT 1`, rt.AccountID, rt.Owner.RunID, target, now, command).
		Scan(&g.id, &g.targetID, &g.address, &g.port, &g.login, &g.principal, &g.hostKeys, &g.command, &g.expiresAt, &g.maxSession)
	return g, err
}

// sweepSSH settles session certificates: one past its end, or whose grant or run credential was
// revoked, is revoked with result ok (its key was only ever in the gateway's memory, and the
// certificate is useless past its end), with a revoke event.
func (b *Broker) sweepSSH(ctx context.Context, now time.Time) (int, error) {
	rows, err := b.DB.Query(ctx, `SELECT d.id::text, d.account_id, rc.id::text, coalesce(rc.run_id::text, ''), rc.host, rc.container_id,
			coalesce(t.name, ''),
			CASE WHEN g.revoked_at IS NOT NULL THEN 'grant revoked: ' || g.revoke_reason
			     WHEN rc.revoked_at IS NOT NULL THEN 'run credential revoked: ' || coalesce(rc.revoke_reason, '')
			     WHEN d.revoked_at IS NOT NULL THEN 'revoked'
			     ELSE 'certificate expired' END
		FROM derived_credentials d
		JOIN run_credentials rc ON rc.id = d.run_credential_id
		LEFT JOIN ssh_grants g ON g.id::text = d.upstream_ref
		LEFT JOIN ssh_targets t ON t.id = g.target_id
		WHERE d.kind = 'ssh_cert' AND d.revoke_result = ''
		  AND (d.revoked_at IS NOT NULL OR d.expires_at <= $1 OR g.revoked_at IS NOT NULL OR rc.revoked_at IS NOT NULL)
		ORDER BY d.minted_at LIMIT 500`, now)
	if err != nil {
		return 0, err
	}
	type done struct {
		id      string
		account int64
		root    root
		name    string
		detail  string
	}
	todo, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (done, error) {
		var d done
		return d, row.Scan(&d.id, &d.account, &d.root.ID, &d.root.Owner.RunID, &d.root.Host, &d.root.ContainerID, &d.name, &d.detail)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range todo {
		err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoked_at = coalesce(revoked_at, $2), revoke_result = 'ok'
				WHERE id = $1::uuid AND revoke_result = ''`, d.id, now)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			n++
			return b.audit(ctx, tx, event{account: d.account, kind: "revoke", root: d.root, derived: d.id, name: "ssh:" + d.name,
				delivery: "proxy", detail: d.detail})
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

var (
	sshAddressRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)
	sshLoginRE     = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	sshPrincipalRE = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,128}$`)
)

// SSHTarget is a target as a browser writes it: where, as whom, the principal its sshd admits
// for that login, its pinned host keys and the longest session. Never a private key.
type SSHTarget struct {
	Name              string   `json:"name"`
	Address           string   `json:"address"`
	Port              int      `json:"port"` // 0: 22
	Login             string   `json:"login"`
	Principal         string   `json:"principal"` // "": the login
	HostKeys          []string `json:"host_keys"`
	MaxSessionSeconds int64    `json:"max_session_seconds"` // 0: one hour
}

func (t *SSHTarget) clean() error {
	if t.Port == 0 {
		t.Port = 22
	}
	if t.Principal == "" {
		t.Principal = t.Login
	}
	if t.MaxSessionSeconds == 0 {
		t.MaxSessionSeconds = 3600
	}
	if looksSecret(t.Name) || looksSecret(t.Address) || looksSecret(t.Login) || looksSecret(t.Principal) {
		return errSSHTargetSecret
	}
	for _, l := range t.HostKeys {
		if looksSecretKeyLine(l) {
			return errSSHTargetSecret
		}
	}
	switch {
	case !sshaccess.ValidTargetName(t.Name):
		return &InputError{"name: lower-case letters, digits, '.', '_' and '-', at most 63"}
	case !sshAddressRE.MatchString(t.Address):
		return &InputError{"address: a host name or IP address"}
	case t.Port < 1 || t.Port > 65535:
		return &InputError{"port: 1 to 65535"}
	case !sshLoginRE.MatchString(t.Login):
		return &InputError{"login: a Unix user name"}
	case !sshPrincipalRE.MatchString(t.Principal):
		return &InputError{"principal: letters, digits, '_', '.', '@' and '-', at most 128"}
	case t.MaxSessionSeconds < 1 || t.MaxSessionSeconds > 8*3600:
		return &InputError{"max_session_seconds: 1 to 28800 (8 hours)"}
	case len(t.HostKeys) == 0 || len(t.HostKeys) > 8:
		return &InputError{"host_keys: one to eight of the target's OpenSSH public host keys, to pin"}
	}
	keys, err := sshaccess.ParseHostKeys(t.HostKeys)
	if err != nil {
		return &InputError{"host_keys: " + strings.TrimPrefix(err.Error(), "sshaccess: ")}
	}
	seen := map[string]bool{}
	t.HostKeys = t.HostKeys[:0]
	for _, k := range keys {
		line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) // without a comment
		if seen[line] {
			return &InputError{"host_keys: the same host key twice: pin each once"}
		}
		seen[line] = true
		t.HostKeys = append(t.HostKeys, line)
	}
	return nil
}

// errSSHTargetSecret refuses a target that holds what looks like a private key, a token or a
// password. It never repeats the input.
var errSSHTargetSecret = &InputError{"this looks like a private key, token or password, and was not taken: " +
	"a target is public metadata only (pin the host's OpenSSH public key lines, as in its /etc/ssh/ssh_host_*_key.pub)"}

var (
	// sshPrivateKeyRE: any private key's armour or PuTTY's file header, wherever it appears.
	sshPrivateKeyRE = regexp.MustCompile(`(?i)PRIVATE KEY|Proc-Type:\s*4,ENCRYPTED|PuTTY-User-Key-File|BEGIN SSH2 ENCRYPTED`)
	// sshTokenRE: common token shapes and a labelled password, outside a key's base64 (which
	// may hold any of these by chance).
	sshTokenRE = regexp.MustCompile(`(?i)\b(gh[pousr]_|github_pat_|glpat-|xox[abprs]-|sk-|sk_live_|rk_live_|pdw_|ibk_|ibak_|imcp_|iwfk_|irt_|igt_)[A-Za-z0-9_-]{8,}|` +
		`\bAKIA[0-9A-Z]{16}\b|\b(password|passphrase|passwd|secret|token|api[_-]?key)\s*[:=]`)
)

// looksSecret is whether a metadata field (not a key's base64) looks like a credential.
func looksSecret(s string) bool {
	return sshPrivateKeyRE.MatchString(s) || sshTokenRE.MatchString(s) || agenttext.Validate(s) != nil
}

// looksSecretKeyLine is whether a host key line looks like (part of) a private key, or its
// comment like a credential: its type and base64 are left out of the token check.
func looksSecretKeyLine(l string) bool {
	if sshPrivateKeyRE.MatchString(l) {
		return true
	}
	fields := strings.Fields(l)
	if len(fields) > 2 {
		return looksSecret(strings.Join(fields[2:], " "))
	}
	return false
}

// SSHHostKeyReview is one pinned host key as the owner checks it: its type and SHA256
// fingerprint, as `ssh-keygen -l` prints them.
type SSHHostKeyReview struct {
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint"`
}

// SSHTargetReview is exactly what registering a target would store, for the owner to check
// before confirming: the defaults filled in and each pinned key's fingerprint. Never a key
// comment, which is not stored.
type SSHTargetReview struct {
	Name              string             `json:"name"`
	Address           string             `json:"address"`
	Port              int                `json:"port"`
	Login             string             `json:"login"`
	Principal         string             `json:"principal"`
	MaxSessionSeconds int64              `json:"max_session_seconds"`
	HostKeys          []SSHHostKeyReview `json:"host_keys"`
}

// Fingerprints are the review's host keys' fingerprints, in order.
func (r SSHTargetReview) Fingerprints() []string {
	out := make([]string, len(r.HostKeys))
	for i, k := range r.HostKeys {
		out[i] = k.Fingerprint
	}
	return out
}

// Digest binds a confirmation to this exact review: every field and every pinned key, in order.
// Registering checks the request's review against it, so a confirmation of one target never
// registers another (another address, login, port, principal, longest session or key).
func (r SSHTargetReview) Digest() string {
	b, _ := json.Marshal(r) // a struct of strings and numbers always marshals
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ReviewSSHTarget validates t as CreateSSHTarget would and returns what it would store. It reads
// nothing but t: no host is looked up or contacted.
func ReviewSSHTarget(t SSHTarget) (SSHTargetReview, error) {
	t.HostKeys = slices.Clone(t.HostKeys)
	if err := t.clean(); err != nil {
		return SSHTargetReview{}, err
	}
	r := SSHTargetReview{Name: t.Name, Address: t.Address, Port: t.Port, Login: t.Login, Principal: t.Principal,
		MaxSessionSeconds: t.MaxSessionSeconds}
	for _, l := range t.HostKeys {
		r.HostKeys = append(r.HostKeys, HostKeyReview(l))
	}
	return r, nil
}

// HostKeyReview is a stored pinned host key line's type and fingerprint ("" for a line that
// does not parse, which the table's writers never store).
func HostKeyReview(line string) SSHHostKeyReview {
	pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return SSHHostKeyReview{}
	}
	return SSHHostKeyReview{Type: pk.Type(), Fingerprint: ssh.FingerprintSHA256(pk)}
}

// CreateSSHTarget adds a target to the account. A live target's name is unique (ErrConflict).
func (a *Admin) CreateSSHTarget(ctx context.Context, account int64, by string, t SSHTarget) (string, error) {
	if err := t.clean(); err != nil {
		return "", err
	}
	var id string
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO ssh_targets
				(account_id, name, address, port, login, principal, host_keys, max_session, created_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, make_interval(secs => $8), $9, $10) RETURNING id::text`,
			account, t.Name, t.Address, t.Port, t.Login, t.Principal, t.HostKeys, t.MaxSessionSeconds, by, now).Scan(&id); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "ssh_target.create",
			ObjectType: "ssh_target",
			ObjectID:   id,
			Summary:    map[string]any{"name": t.Name, "address": t.Address, "port": t.Port, "login": t.Login},
		})
	})
	if isUnique(err) {
		return "", ErrConflict
	}
	return id, err
}

// DisableSSHTarget removes the account's target id: its live grants are revoked (target_disabled)
// in the same statement, and the gateway ends their sessions.
func (a *Admin) DisableSSHTarget(ctx context.Context, account int64, id string) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	now := a.now()
	return pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `UPDATE ssh_targets SET disabled_at = $3 WHERE id = $1::uuid AND account_id = $2 AND disabled_at IS NULL RETURNING name`,
			id, account, now).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "ssh_target.disable",
			ObjectType: "ssh_target",
			ObjectID:   id,
			Summary:    map[string]any{"name": name},
		})
	})
}

// SSHGrantSpec is a grant as a browser writes it: one container run, one live target by name,
// until ExpiresAt (at most 24 hours away), optionally one exact command. TargetID, when given,
// binds it to the very target the owner reviewed: a target removed and replaced under the same
// name since is refused (ErrNotFound), never granted. Without it (older callers) the live
// target of that name is granted.
type SSHGrantSpec struct {
	RunID     string    `json:"run_id"`
	Target    string    `json:"target"`
	TargetID  string    `json:"target_id,omitempty"`
	Command   string    `json:"command"` // "": any command
	Reason    string    `json:"reason"`
	ExpiresAt time.Time `json:"expires_at"`
}

// GrantSSH gives a live container run of the account SSH access to a live target.
func (a *Admin) GrantSSH(ctx context.Context, account int64, by string, g SSHGrantSpec) (string, error) {
	now := a.now()
	switch {
	case !isUUID(g.RunID) || !sshaccess.ValidTargetName(g.Target) || (g.TargetID != "" && !isUUID(g.TargetID)):
		return "", ErrNotFound
	case by == "":
		return "", &InputError{"no one to grant it"}
	case !g.ExpiresAt.After(now) || g.ExpiresAt.After(now.Add(24*time.Hour)):
		return "", &InputError{"expires_at: in the future, at most 24 hours away"}
	case len(g.Command) > 4096 || strings.ContainsRune(g.Command, 0):
		return "", &InputError{"command: at most 4096 bytes"}
	case len(g.Reason) > 500:
		return "", &InputError{"reason: at most 500 characters"}
	case agenttext.Validate(g.Command+" "+g.Reason) != nil:
		return "", &InputError{"command and reason may not hold a credential"}
	}
	var id string
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		var runtime, status, target string
		err := tx.QueryRow(ctx, `SELECT r.runtime, r.status FROM workflow_runs r
			WHERE r.id = $1::uuid AND r.account_id = $2
			FOR SHARE OF r`, g.RunID, account).Scan(&runtime, &status)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		}
		// The live target of that name (and id, when the browser names the one it reviewed),
		// locked so that its removal waits for this grant (and then revokes it) or comes first.
		err = tx.QueryRow(ctx, `SELECT id::text FROM ssh_targets
			WHERE account_id = $1 AND name = $2 AND disabled_at IS NULL AND ($3 = '' OR id = nullif($3, '')::uuid)
			FOR SHARE`, account, g.Target, g.TargetID).Scan(&target)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case runtime != "container":
			return &InputError{"SSH grants are for V2 container runs; a V1 run's agents use their host's own SSH"}
		case status == "succeeded" || status == "failed" || status == "canceled":
			return &InputError{"the run has ended"}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO ssh_grants (account_id, run_id, target_id, command, reason, granted_by, granted_at, expires_at)
			VALUES ($1, $2::uuid, $3::uuid, nullif($4, ''), $5, $6, $7, $8) RETURNING id::text`,
			account, g.RunID, target, g.Command, g.Reason, by, now, g.ExpiresAt).Scan(&id); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "ssh_grant.create",
			ObjectType: "ssh_grant",
			ObjectID:   id,
			Summary:    map[string]any{"run_id": g.RunID, "target": g.Target, "expires_at": g.ExpiresAt},
		})
	})
	return id, err
}

// RevokeSSHGrant revokes the account's live grant id; the gateway ends its open sessions at once
// (NOTIFY ssh_grant_revoked).
func (a *Admin) RevokeSSHGrant(ctx context.Context, account int64, by, id string) error {
	if !isUUID(id) || by == "" {
		return ErrNotFound
	}
	now := a.now()
	return pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE ssh_grants SET revoked_at = $3, revoked_by = $4, revoke_reason = 'manual'
			WHERE id = $1::uuid AND account_id = $2 AND revoked_at IS NULL`, id, account, now, by)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "ssh_grant.revoke",
			ObjectType: "ssh_grant",
			ObjectID:   id,
		})
	})
}
