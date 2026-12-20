package gateway

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/sshaccess"
)

// SSHSource signs one session's certificate (the secret broker's /v1/ssh,
// secretbroker.Client.SSH). Refusals are the broker's: *secretbroker.DeniedError,
// secretbroker.ErrUnauthorized, secretbroker.ErrBadRequest, secretbroker.ErrEngine.
type SSHSource interface {
	SSH(ctx context.Context, req secretbroker.SSHRequest) (secretbroker.SSHSession, error)
}

// SSHGrants says whether a grant still stands (DBSSHGrants): checked while a session runs, beside
// the revocation notices (SSHRoute.Revoke).
type SSHGrants interface {
	Live(ctx context.Context, account int64, grant string) (bool, error)
}

// SSHSessionRecord is one brokered session, as ssh_sessions keeps it: metadata only. Never a key,
// and never the command's text, its stdin or its output, which may hold anything.
type SSHSessionRecord struct {
	AccountID    int64
	GrantID      string
	RunID        string
	TargetID     string
	CredentialID string
	Host         string
	CommandMatch string // pinned (the grant's exact command) or unpinned
	CommandBytes int
	CertSerial   string
	StartedAt    time.Time
	ExpiresAt    time.Time
}

// SSHSessionLog records sessions (DBSSHSessions).
type SSHSessionLog interface {
	Start(ctx context.Context, rec SSHSessionRecord) (string, error)
	End(ctx context.Context, id, reason string, exitStatus *int, detail string, at time.Time) error
}

// DefaultSSHRecheck is how often a session's grant and gateway token are read again, beside the
// revocation notices.
const DefaultSSHRecheck = 15 * time.Second

// Why a session was ended from the gateway's side.
var (
	errSSHRevoked    = errors.New("the SSH grant was revoked, or the run or its gateway token ended")
	errSSHExpired    = errors.New("the SSH grant reached its end")
	errSSHDrained    = errors.New("the gateway stopped")
	errSSHClientGone = errors.New("the agent went away")
)

// SSHRoute is the gateway's /ssh/<target> route (V2): one SSH session to an administration target for a
// run's agent, over an HTTP upgrade (sshaccess.UpgradeProtocol) that `intelligence ssh` makes
// through the run's relay. The container never holds a key and never reaches the target: the
// gateway checks the run's gateway token (its host, the ssh route), asks the secret broker for a
// certificate the run's live grant allows (one session, one command, until the grant's end), dials
// the target, pins its host key and runs the command, with no pty and no forwarding of any kind.
//
// A session ends when its command exits, and from the gateway's side when its grant is revoked
// (Revoke, from NOTIFY ssh_grant_revoked; a run's end and a target's removal revoke too), when
// the grant reaches its end, when a re-check finds the grant or the gateway token gone, on a hard
// revoke of the token (Cut), when the agent goes away, or when the gateway drains. Closing the
// session ends the command on the target (sshaccess.Wrap). Each session is an ssh_sessions row.
// Everything else goes to Next.
type SSHRoute struct {
	Verifier TokenVerifier
	WhoIs    HostResolver
	Source   SSHSource
	Grants   SSHGrants     // nil: only notices, expiry and the token re-check end a session
	Log      SSHSessionLog // nil: no records
	Activity *RunActivity
	Next     http.Handler

	// Dial reaches targets; nil is a net.Dialer.
	Dial                       func(ctx context.Context, network, addr string) (net.Conn, error)
	Recheck                    time.Duration // zero: DefaultSSHRecheck
	TrustForwardedFromLoopback bool
	TrustedForwarders          *Forwarders
	Logf                       func(format string, args ...any)
	Now                        func() time.Time

	mu       sync.Mutex
	sessions map[*sshSession]struct{}
}

type sshSession struct {
	grant, credential string
	cancel            context.CancelCauseFunc
	done              chan struct{}
}

func (s *SSHRoute) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *SSHRoute) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (s *SSHRoute) recheck() time.Duration {
	if s.Recheck > 0 {
		return s.Recheck
	}
	return DefaultSSHRecheck
}

func (s *SSHRoute) each(match func(*sshSession) bool, cause error) int {
	s.mu.Lock()
	var hit []*sshSession
	for x := range s.sessions {
		if match(x) {
			hit = append(hit, x)
		}
	}
	s.mu.Unlock()
	for _, x := range hit {
		x.cancel(cause)
	}
	return len(hit)
}

// Revoke ends every open session of grant at once, and returns how many.
func (s *SSHRoute) Revoke(grant string) int {
	return s.each(func(x *sshSession) bool { return x.grant == grant }, errSSHRevoked)
}

// Cut ends every open session on the gateway token id at once (a hard revoke).
func (s *SSHRoute) Cut(id string) int {
	return s.each(func(x *sshSession) bool { return x.credential == id }, errSSHRevoked)
}

// Drain waits for open sessions, then Next's (SessionDrainer). When ctx ends first it ends what is
// left (drained), waits for each to be recorded, and returns ctx's error.
func (s *SSHRoute) Drain(ctx context.Context) error {
	for {
		s.mu.Lock()
		var x *sshSession
		for y := range s.sessions {
			x = y
			break
		}
		s.mu.Unlock()
		if x == nil {
			break
		}
		select {
		case <-x.done:
		case <-ctx.Done():
			s.mu.Lock()
			left := make([]*sshSession, 0, len(s.sessions))
			for y := range s.sessions {
				left = append(left, y)
			}
			s.mu.Unlock()
			for _, y := range left {
				y.cancel(errSSHDrained)
			}
			for _, y := range left {
				<-y.done
			}
			if d, ok := s.Next.(SessionDrainer); ok {
				_ = d.Drain(ctx)
			}
			return ctx.Err()
		}
	}
	if d, ok := s.Next.(SessionDrainer); ok {
		return d.Drain(ctx)
	}
	return nil
}

// sshTarget is the request's target name, or ok false when the request is not for /ssh/.
func sshTarget(r *http.Request) (string, bool) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/ssh/")
	if !ok && r.URL.Path != "/ssh" {
		return "", false
	}
	return rest, true
}

func (s *SSHRoute) refuse(w http.ResponseWriter, status int, typ, msg string) {
	secretError(w, "ssh", status, typ, msg)
}

func (s *SSHRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target, ok := sshTarget(r)
	if !ok {
		if s.Next == nil {
			http.NotFound(w, r)
			return
		}
		s.Next.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost || !sshaccess.IsUpgrade(r) || target == "" || strings.Contains(target, "/") {
		s.refuse(w, http.StatusBadRequest, errBadRequest, "an SSH session is POST /ssh/<target> with Upgrade: "+sshaccess.UpgradeProtocol+" (use intelligence ssh)")
		return
	}
	command, ok := sshaccess.ParseCommand(r.Header)
	if !ok {
		s.refuse(w, http.StatusBadRequest, errBadRequest, "no command, or one over 16 KiB, in "+sshaccess.CommandHeader)
		return
	}
	tok := clientToken(r)
	grant, host, ref := authenticate(r.Context(), r, tok, s.WhoIs, s.Verifier, s.TrustForwardedFromLoopback, s.TrustedForwarders, s.logf)
	if ref != nil {
		s.refuse(w, ref.status, ref.typ, ref.msg)
		s.logf("gateway: ssh %s host=%q refused %d: %s", target, host, ref.status, ref.msg)
		return
	}
	if grant.RunID == "" || !grant.AllowsRoute(secretbroker.SSHRoute) {
		s.refuse(w, http.StatusForbidden, errForbidden, "this gateway token does not allow SSH sessions (the ssh route of a V2 run)")
		return
	}
	sess, err := s.Source.SSH(r.Context(), secretbroker.SSHRequest{GatewayToken: tok, Host: host, Target: target, Command: command})
	if err != nil {
		var denied *secretbroker.DeniedError
		switch {
		case errors.As(err, &denied):
			s.refuse(w, http.StatusForbidden, errForbidden, denied.Reason+": ask the run's owner for an SSH grant (README, SSH access (V2))")
		case errors.Is(err, secretbroker.ErrUnauthorized):
			s.refuse(w, http.StatusUnauthorized, errUnauthorized, "the secret broker did not accept this run's gateway token")
		case errors.Is(err, secretbroker.ErrBadRequest):
			s.refuse(w, http.StatusBadRequest, errBadRequest, "the secret broker refused the request: a target name and a command")
		case errors.Is(err, secretbroker.ErrEngine):
			s.refuse(w, http.StatusServiceUnavailable, errNotConfigured, "SSH access is not set up: no SSH user CA in the secret broker")
		case errors.Is(err, secretbroker.ErrNotFound):
			// a secret broker released before SSH access has no /v1/ssh
			s.refuse(w, http.StatusServiceUnavailable, errNotConfigured, "SSH access is not available yet: the secret broker predates it (deploy the broker with the gateway)")
		default:
			s.logf("gateway: ssh %s run=%s: the secret broker: %v", target, grant.RunID, err)
			s.refuse(w, http.StatusServiceUnavailable, errUnavailable, "the gateway cannot reach the secret broker right now")
		}
		return
	}
	keys, err := sshaccess.ParseHostKeys(sess.HostKeys)
	if err != nil {
		s.refuse(w, http.StatusServiceUnavailable, errUnavailable, "the target's pinned host keys cannot be read")
		return
	}
	signer, err := sess.Key.Signer()
	if err != nil {
		s.refuse(w, http.StatusServiceUnavailable, errUnavailable, "the session's certificate cannot be used")
		return
	}

	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	defer cancel(nil)
	x := &sshSession{grant: sess.GrantID, credential: grant.CredentialID, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[*sshSession]struct{}{}
	}
	s.sessions[x] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.sessions, x)
		s.mu.Unlock()
		close(x.done)
	}()
	defer s.Activity.Begin(grant.AccountID, grant.RunID)()

	start := s.now()
	var logID string
	if s.Log != nil {
		logID, err = s.Log.Start(ctx, SSHSessionRecord{AccountID: sess.AccountID, GrantID: sess.GrantID, RunID: sess.RunID, TargetID: sess.TargetID,
			CredentialID: sess.CredentialID, Host: host, CommandMatch: commandMatch(sess.Pinned), CommandBytes: len(command),
			CertSerial: strconv.FormatUint(sess.Key.Cert.Serial, 10),
			StartedAt:  start, ExpiresAt: sess.ExpiresAt})
		if err != nil {
			s.logf("gateway: ssh %s run=%s: recording the session: %v", target, grant.RunID, err)
			s.refuse(w, http.StatusServiceUnavailable, errUnavailable, "the gateway cannot record the session right now")
			return
		}
	}

	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		s.finish(logID, sshaccess.End{Ended: sshaccess.EndError, Message: "cannot upgrade"})
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Time{})
	_, err = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + sshaccess.UpgradeProtocol + "\r\nConnection: Upgrade\r\n\r\n")
	if err == nil {
		err = brw.Flush()
	}
	if err != nil {
		s.finish(logID, sshaccess.End{Ended: sshaccess.EndClientGone})
		return
	}

	// The grant's end, the re-check and the notices end the session from here.
	expiry := time.AfterFunc(sess.ExpiresAt.Sub(s.now()), func() { cancel(errSSHExpired) })
	defer expiry.Stop()
	go s.watch(ctx, cancel, tok, host, grant.AccountID, sess.GrantID)

	s.logf("gateway: ssh %s run=%s grant=%s: session started (until %s)", target, grant.RunID, sess.GrantID, sess.ExpiresAt.UTC().Format(time.RFC3339))
	var end sshaccess.End
	_ = sshaccess.ServeConn(struct {
		io.Reader
		io.Writer
	}{brw, conn}, func() { cancel(errSSHClientGone) }, func(stdin io.Reader, stdout, stderr io.Writer) sshaccess.End {
		res, err := sshaccess.Run(ctx, sshaccess.Target{Addr: sess.Addr, Login: sess.Login, HostKeys: keys}, signer, sess.Command,
			stdin, stdout, stderr, sshaccess.Options{Dial: s.Dial})
		end = sshEnd(res, err, context.Cause(ctx))
		return end
	})
	s.finish(logID, end)
	s.logf("gateway: ssh %s run=%s grant=%s: session ended: %s %d", target, grant.RunID, sess.GrantID, end.Ended, end.ExitStatus)
}

func commandMatch(pinned bool) string {
	if pinned {
		return "pinned"
	}
	return "unpinned"
}

// watch re-reads the grant and the gateway token every Recheck until ctx ends, and ends the
// session when either is gone.
func (s *SSHRoute) watch(ctx context.Context, cancel context.CancelCauseFunc, tok, host string, account int64, grant string) {
	t := time.NewTicker(s.recheck())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := s.Verifier.Verify(ctx, tok, host); err != nil && ctx.Err() == nil {
			if isRefusal(err) {
				cancel(errSSHRevoked)
				return
			}
			s.logf("gateway: ssh re-check of the gateway token: %v", err)
		}
		if s.Grants == nil {
			continue
		}
		live, err := s.Grants.Live(ctx, account, grant)
		switch {
		case err != nil && ctx.Err() == nil:
			s.logf("gateway: ssh re-check of grant %s: %v", grant, err)
		case err == nil && !live:
			cancel(errSSHRevoked)
			return
		}
	}
}

// isRefusal is whether a verify error says the token is no good (not that the check failed).
func isRefusal(err error) bool {
	for known := range refusals {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

func (s *SSHRoute) finish(id string, end sshaccess.End) {
	if s.Log == nil || id == "" {
		return
	}
	var exit *int
	if end.Ended == sshaccess.EndExit {
		v := end.ExitStatus
		exit = &v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Log.End(ctx, id, end.Ended, exit, end.Message, s.now()); err != nil {
		s.logf("gateway: ssh: recording the end of session %s: %v", id, err)
	}
}

// sshEnd is how the session ended, for the agent and the record.
func sshEnd(res sshaccess.Result, err error, cause error) sshaccess.End {
	if res.Ended == sshaccess.EndCanceled || (err != nil && cause != nil) {
		switch {
		case errors.Is(cause, errSSHExpired):
			return sshaccess.End{Ended: sshaccess.EndExpired, ExitStatus: 255, Message: "the SSH grant reached its end; the command was ended on the target"}
		case errors.Is(cause, errSSHDrained):
			return sshaccess.End{Ended: sshaccess.EndDrained, ExitStatus: 255, Message: "the gateway stopped; the command was ended on the target"}
		case errors.Is(cause, errSSHClientGone):
			return sshaccess.End{Ended: sshaccess.EndClientGone, ExitStatus: 255}
		default:
			return sshaccess.End{Ended: sshaccess.EndRevoked, ExitStatus: 255, Message: "the SSH grant was revoked or the run ended; the command was ended on the target"}
		}
	}
	switch {
	case errors.Is(err, sshaccess.ErrHostKey):
		return sshaccess.End{Ended: sshaccess.EndError, ExitStatus: 255, Message: "the target's host key is not its pinned key: refused"}
	case errors.Is(err, sshaccess.ErrAuth):
		return sshaccess.End{Ended: sshaccess.EndError, ExitStatus: 255, Message: "the target refused the session's certificate (does it trust the account's SSH user CA for this principal?)"}
	case err != nil:
		return sshaccess.End{Ended: sshaccess.EndError, ExitStatus: 255, Message: "the gateway could not reach or run the command on the target"}
	case res.Ended == sshaccess.EndLost:
		return sshaccess.End{Ended: sshaccess.EndLost, ExitStatus: 255, Message: "the connection to the target dropped"}
	}
	return sshaccess.End{Ended: sshaccess.EndExit, ExitStatus: res.ExitStatus, Signal: res.Signal}
}

// DBSSHGrants reads ssh_grants as the database owner, and listens for revocations.
type DBSSHGrants struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

// Live: not revoked, not past its end, its target not removed and its run not ended.
func (d *DBSSHGrants) Live(ctx context.Context, account int64, grant string) (bool, error) {
	now := time.Now()
	if d.Now != nil {
		now = d.Now()
	}
	var live bool
	err := d.DB.QueryRow(ctx, `SELECT g.revoked_at IS NULL AND g.expires_at > $3 AND t.disabled_at IS NULL
			AND r.status NOT IN ('succeeded', 'failed', 'canceled')
		FROM ssh_grants g JOIN ssh_targets t ON t.id = g.target_id JOIN workflow_runs r ON r.id = g.run_id
		WHERE g.id = $1::uuid AND g.account_id = $2`, grant, account, now).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return live, err
}

// Run listens for ssh_grant_revoked until ctx ends and calls revoked with each grant's id,
// reconnecting after an error.
func (d *DBSSHGrants) Run(ctx context.Context, revoked func(grant string), logf func(string, ...any)) {
	for ctx.Err() == nil {
		err := d.listen(ctx, revoked)
		if err != nil && ctx.Err() == nil {
			if logf != nil {
				logf("gateway: ssh grant revocation listener: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func (d *DBSSHGrants) listen(ctx context.Context, revoked func(string)) error {
	conn, err := d.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN ssh_grant_revoked"); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN ssh_grant_revoked") }()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		revoked(n.Payload)
	}
}

// DBSSHSessions writes ssh_sessions as the database owner: metadata only, never the command's
// text, its stdin or its output.
type DBSSHSessions struct{ DB *pgxpool.Pool }

func (d *DBSSHSessions) Start(ctx context.Context, rec SSHSessionRecord) (string, error) {
	var id string
	err := d.DB.QueryRow(ctx, `INSERT INTO ssh_sessions (account_id, grant_id, run_id, target_id, derived_credential_id, host,
			command_match, command_bytes, cert_serial, started_at, expires_at)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, nullif($5, '')::uuid, $6, $7, $8, $9, $10, $11) RETURNING id::text`,
		rec.AccountID, rec.GrantID, rec.RunID, rec.TargetID, rec.CredentialID, rec.Host, rec.CommandMatch, rec.CommandBytes,
		rec.CertSerial, rec.StartedAt, rec.ExpiresAt).Scan(&id)
	return id, err
}

func (d *DBSSHSessions) End(ctx context.Context, id, reason string, exitStatus *int, detail string, at time.Time) error {
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_, err := d.DB.Exec(ctx, `UPDATE ssh_sessions SET ended_at = $2, end_reason = $3, exit_status = $4, detail = $5
		WHERE id = $1::uuid AND ended_at IS NULL`, id, at, reason, exitStatus, detail)
	return err
}
