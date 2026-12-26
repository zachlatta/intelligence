package accounts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Failed sign-ins are counted per client address, per account, and per address and account together
// (sign_in_backoffs). Past a few of them each next attempt waits, longer after every failure up to a
// limit, and is refused before any password is hashed. A refused attempt lengthens no wait.
//
// The three are cleared by different successes. Any sign-in clears its address, so what an address
// failed at on one account is also counted by itself, and only that account's own success there
// clears it.
//
// Failures from other addresses make an account wait too, so the addresses that wait for it queue: each
// is given a turn of its own, one wait after the turn before it, which nothing that happens later
// moves. A turn not used soon after its time is gone. However many addresses there are, an account's
// passwords are then checked at the pace of one address's. An address the account has signed in from
// does not queue: its turn is at most a minute away.

// backoff is how waits grow: none before the free'th failure, base after it, doubling up to most.
type backoff struct {
	free       int
	base, most time.Duration
}

var (
	addressBackoff = backoff{free: 5, base: 2 * time.Second, most: 15 * time.Minute}
	pairBackoff    = addressBackoff // an address's failures on one account
	// An account's failures may be someone else's, so its waits start later and stay short.
	accountBackoff = backoff{free: 10, base: 2 * time.Second, most: time.Minute}
)

const (
	// forgetFailuresAfter with no failure, the count starts again.
	forgetFailuresAfter = 24 * time.Hour
	// turnGrace is how long after its time a turn can still be used.
	turnGrace = 2 * time.Minute
	// longestQueue is how far ahead turns are given: past it an address is only told to wait.
	longestQueue = 24 * time.Hour
	// rememberAddressFor since an account last signed in from it, an address does not queue.
	rememberAddressFor = 365 * 24 * time.Hour
)

func (b backoff) after(failures int) time.Duration {
	if failures < b.free {
		return 0
	}
	d := b.base
	for range failures - b.free {
		if d *= 2; d >= b.most {
			return b.most
		}
	}
	return d
}

// TooManyAttemptsError is a sign-in refused, without its password being checked, until RetryAfter
// has passed. It is the same whether or not the account exists.
type TooManyAttemptsError struct{ RetryAfter time.Duration }

// Seconds is RetryAfter in whole seconds, at least one, never less than the wait.
func (e *TooManyAttemptsError) Seconds() int {
	return max(1, int((e.RetryAfter+time.Second-1)/time.Second))
}

func (e *TooManyAttemptsError) Error() string {
	return fmt.Sprintf("too many sign-in attempts: try again in %d seconds", e.Seconds())
}

// signInAttempt is an attempt counted as failed before its password is checked, so that attempts
// made at once cannot all pass on the same count. Success, or an error that is not the caller's,
// takes it back.
type signInAttempt struct{ address, pair, account countedFailure }

type backoffRow struct {
	subject      string
	account      *int64
	afterFailure backoff

	failures    int
	last, retry time.Time

	// Of a pair: its turn while the account waits, and when the account last signed in there.
	turn, signedIn *time.Time
	// Of an account: when the next turn is, while others have theirs before it, and how many failures
	// it will have by then if they all fail.
	nextTurn    *time.Time
	turnsFailed int
}

func (b backoffRow) failuresAt(now time.Time) int {
	if now.Sub(b.last) >= forgetFailuresAfter {
		return 0
	}
	return b.failures
}

// countedFailure is a row as one failure left it, and as it was.
type countedFailure struct {
	was   backoffRow
	retry time.Time
}

// SignIn is Authenticate for a caller at clientAddr, or TooManyAttemptsError while it has to wait.
func (s *Store) SignIn(ctx context.Context, username, password, clientAddr string) (Account, error) {
	attempt, err := s.beginSignIn(ctx, username, clientAddr)
	if err != nil {
		return Account{}, err
	}
	a, err := s.Authenticate(ctx, username, password)
	// A caller that hangs up does not change what its attempt counts for.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var serr error
	if errors.Is(err, ErrBadCredentials) {
		serr = s.forgetOldFailures(settle)
	} else {
		serr = s.takeBack(settle, attempt, err == nil)
	}
	if serr != nil {
		log.Printf("accounts: sign-in backoff: %v", serr)
	}
	return a, err
}

func (s *Store) beginSignIn(ctx context.Context, username, clientAddr string) (signInAttempt, error) {
	now := s.Now().UTC().Truncate(time.Microsecond) // as Postgres keeps it
	name := normalize(username)
	var id *int64
	if err := s.p.QueryRow(ctx, `SELECT (SELECT id FROM accounts WHERE username = $1)`, name).Scan(&id); err != nil {
		return signInAttempt{}, err
	}
	address := backoffRow{subject: addressSubject(clientAddr), afterFailure: addressBackoff}
	account := backoffRow{subject: s.unknownSubject(name), account: id, afterFailure: accountBackoff}
	if id != nil {
		account.subject = "account:" + strconv.FormatInt(*id, 10)
	}
	pair := backoffRow{subject: account.subject + " " + address.subject, account: id, afterFailure: pairBackoff}

	// Most refusals end here, with nothing written.
	if err := s.readBackoffs(ctx, &address, &pair, &account); err != nil {
		return signInAttempt{}, err
	}
	if w := signInWaitAt(now, address, pair, account); w.wait > 0 && w.newTurn == nil {
		return signInAttempt{}, &TooManyAttemptsError{w.wait}
	}
	var attempt signInAttempt
	var refused *TooManyAttemptsError
	err := pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		// Always in this order, so two attempts never wait for each other.
		for _, b := range []*backoffRow{&address, &pair, &account} {
			if err := lockBackoff(ctx, tx, b, now); err != nil {
				return err
			}
		}
		if w := signInWaitAt(now, address, pair, account); w.wait > 0 {
			refused = &TooManyAttemptsError{w.wait}
			if w.newTurn == nil {
				return refused
			}
			return giveTurn(ctx, tx, pair, account, w, now)
		}
		var err error
		if attempt.address, err = countFailure(ctx, tx, address, now); err != nil {
			return err
		}
		if attempt.pair, err = countFailure(ctx, tx, pair, now); err != nil {
			return err
		}
		attempt.account, err = countFailure(ctx, tx, account, now)
		return err
	})
	if err == nil && refused != nil {
		err = refused
	}
	return attempt, err
}

// signInWait is how long an attempt must wait, 0 when it may go on, and the turn to give its pair, when
// it needs one. queued says the turn is the account's next, not one of a remembered address.
type signInWait struct {
	wait    time.Duration
	newTurn *time.Time
	queued  bool
}

func signInWaitAt(now time.Time, address, pair, account backoffRow) signInWait {
	// Its own failures come first: it has no turn before they let it use one.
	if own := later(address.retry, pair.retry); own.After(now) {
		return signInWait{wait: own.Sub(now)}
	}
	next := account.retry
	if account.nextTurn != nil {
		next = later(next, *account.nextTurn)
	}
	if !next.After(now) {
		return signInWait{}
	}
	if pair.turn != nil && !now.After(pair.turn.Add(turnGrace)) {
		return signInWait{wait: max(0, pair.turn.Sub(now))}
	}
	if pair.signedIn != nil && now.Sub(*pair.signedIn) < rememberAddressFor {
		if soon := now.Add(accountBackoff.most); soon.Before(next) {
			next = soon
		}
		return signInWait{wait: next.Sub(now), newTurn: &next}
	}
	if next.Sub(now) > longestQueue {
		return signInWait{wait: next.Sub(now)}
	}
	return signInWait{wait: next.Sub(now), newTurn: &next, queued: true}
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// giveTurn keeps w's turn for pair. A queued one moves the account's next turn on by the wait that
// follows when this one, like those before it, fails.
func giveTurn(ctx context.Context, tx pgx.Tx, pair, account backoffRow, w signInWait, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE sign_in_backoffs SET turn_at = $2 WHERE subject = $1`, pair.subject, w.newTurn); err != nil {
		return err
	}
	if !w.queued {
		return nil
	}
	failures := account.failuresAt(now)
	if account.nextTurn != nil && account.nextTurn.After(now) {
		failures = max(failures, account.turnsFailed)
	}
	failures++
	next := w.newTurn.Add(max(accountBackoff.base, accountBackoff.after(failures)))
	_, err := tx.Exec(ctx, `UPDATE sign_in_backoffs SET next_turn_at = $2, next_turn_failures = $3 WHERE subject = $1`, account.subject, next, failures)
	return err
}

const backoffCols = `failures, last_failed_at, retry_at, turn_at, signed_in_at, next_turn_at, next_turn_failures`

func (b *backoffRow) dest() []any {
	return []any{&b.failures, &b.last, &b.retry, &b.turn, &b.signedIn, &b.nextTurn, &b.turnsFailed}
}

// readBackoffs fills in those of rows that there are, without locking them.
func (s *Store) readBackoffs(ctx context.Context, rows ...*backoffRow) error {
	batch := &pgx.Batch{}
	for _, b := range rows {
		batch.Queue(`SELECT `+backoffCols+` FROM sign_in_backoffs WHERE subject = $1`, b.subject).QueryRow(func(row pgx.Row) error {
			if err := row.Scan(b.dest()...); !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return nil
		})
	}
	return s.p.SendBatch(ctx, batch).Close()
}

// lockBackoff makes b's row if there is none, locks it and reads it.
func lockBackoff(ctx context.Context, tx pgx.Tx, b *backoffRow, now time.Time) error {
	return tx.QueryRow(ctx, `INSERT INTO sign_in_backoffs AS b (subject, account_id, failures, last_failed_at, retry_at)
		VALUES ($1, $2, 0, $3, $3)
		ON CONFLICT (subject) DO UPDATE SET failures = b.failures
		RETURNING `+backoffCols, b.subject, b.account, now).Scan(b.dest()...)
}

// countFailure adds a failure at now to b, whose row is locked, and uses up its turn.
func countFailure(ctx context.Context, tx pgx.Tx, b backoffRow, now time.Time) (countedFailure, error) {
	failures := b.failuresAt(now) + 1
	// An attempt on its turn may come before the account's wait is over, and does not shorten it.
	c := countedFailure{was: b, retry: later(b.retry, now.Add(b.afterFailure.after(failures)))}
	_, err := tx.Exec(ctx, `UPDATE sign_in_backoffs SET failures = $2, last_failed_at = $3, retry_at = $4, turn_at = NULL WHERE subject = $1`,
		b.subject, failures, now, c.retry)
	return c, err
}

// takeBack uncounts attempt. After a success it clears the address, and what the address failed at on
// this account, and remembers that the account signed in there.
func (s *Store) takeBack(ctx context.Context, attempt signInAttempt, succeeded bool) error {
	return pgx.BeginFunc(ctx, s.p, func(tx pgx.Tx) error {
		counted := []countedFailure{attempt.address, attempt.pair, attempt.account}
		if succeeded {
			if _, err := tx.Exec(ctx, `DELETE FROM sign_in_backoffs WHERE subject = $1`, attempt.address.was.subject); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE sign_in_backoffs SET failures = 0, retry_at = $2, turn_at = NULL, signed_in_at = $2 WHERE subject = $1`,
				attempt.pair.was.subject, s.Now()); err != nil {
				return err
			}
			counted = counted[2:]
		}
		for _, c := range counted {
			if _, err := tx.Exec(ctx, `UPDATE sign_in_backoffs SET failures = greatest(failures - 1, 0),
				retry_at = CASE WHEN retry_at = $2 THEN $3 ELSE retry_at END, turn_at = coalesce(turn_at, $4) WHERE subject = $1`,
				c.was.subject, c.retry, c.was.retry, c.was.turn); err != nil {
				return err
			}
		}
		return nil
	})
}

// forgetOldFailures deletes some of the rows that no longer say anything: their count would start
// again, their turns have passed, and no sign-in there is remembered.
func (s *Store) forgetOldFailures(ctx context.Context) error {
	now := s.Now()
	_, err := s.p.Exec(ctx, `DELETE FROM sign_in_backoffs WHERE subject IN (
		SELECT subject FROM sign_in_backoffs WHERE last_failed_at <= $1 AND coalesce(turn_at <= $1, true)
			AND coalesce(next_turn_at <= $1, true) AND coalesce(signed_in_at <= $2, true)
		ORDER BY last_failed_at LIMIT 100 FOR UPDATE SKIP LOCKED)`, now.Add(-forgetFailuresAfter), now.Add(-rememberAddressFor))
	return err
}

// addressSubject is what failures from addr are counted under: the address, or the /64 of a public
// IPv6 one, which is one network's to use as it likes. A private IPv6 address (a tailnet's
// are) counts by itself, since one /64 there holds many machines.
func addressSubject(addr string) string {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return "address:unknown"
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() && ip.IsGlobalUnicast() && !ip.IsPrivate() {
		if p, err := ip.Prefix(64); err == nil {
			return "address:" + p.String()
		}
	}
	return "address:" + ip.String()
}

// unknownSubject is what failures for a username nobody has are counted under: a keyed hash, since
// people type passwords there.
func (s *Store) unknownSubject(name string) string {
	mac := hmac.New(sha256.New, s.SignInKey)
	_, _ = mac.Write([]byte(name))
	return "unknown:" + hex.EncodeToString(mac.Sum(nil))
}
