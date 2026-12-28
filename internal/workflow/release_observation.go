package workflow

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReleaseStatusStaleAfter allows one missed minute of the queue watchdog.
const ReleaseStatusStaleAfter = 2 * time.Minute

// RefreshReleaseStatuses covers even queues beyond the planner's limit. Include the configured
// repository before its first handover, and retire observations of queues that have gone away.
func (e *Engine) RefreshReleaseStatuses(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT account_id, repo FROM repo_queue_settings
		UNION SELECT account_id, repository FROM merge_queue_release_status`)
	if err != nil {
		return err
	}
	repos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepo, error) {
		var k queueRepo
		return k, row.Scan(&k.account, &k.repo)
	})
	if err != nil {
		return err
	}
	var errs []error
	for k := range e.trains {
		errs = append(errs, e.RefreshReleaseStatus(ctx, k.account, k.repo))
	}
	for _, k := range repos {
		if _, bound := e.binding(k); !bound {
			errs = append(errs, e.RefreshReleaseStatus(ctx, k.account, k.repo))
		}
	}
	return errors.Join(errs...)
}

// RefreshReleaseStatus publishes the server's observation for readers. No lock or connection is
// held while asking about streams or repository rules. An older pass cannot overwrite a newer one.
func (e *Engine) RefreshReleaseStatus(ctx context.Context, account int64, repo string) error {
	k := queueRepo{account, repo}
	var at time.Time
	if err := e.p.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&at); err != nil {
		return err
	}
	s, err := readLandSettings(ctx, e.p, k)
	if errors.Is(err, ErrNotFound) {
		if _, bound := e.binding(k); !bound {
			_, err = e.p.Exec(ctx, `DELETE FROM merge_queue_release_status WHERE account_id=$1 AND repository=$2 AND observed_at <= $3`, account, repo, at)
			return err
		}
		// No settings yet. The file and confirmation are both absent.
	} else if err != nil {
		return err
	}
	status, err := e.releaseStatus(ctx, k, s)
	if err != nil {
		return err
	}
	_, err = e.p.Exec(ctx, `INSERT INTO merge_queue_release_status
		(account_id, repository, effective_mode, confirmed, can_confirm, confirm_token, requirements_json, notices_json,
		 signing_host_ready, rules_mismatch, rules_mismatch_reason, login_check_matches, login_check_fresh, observed_at)
		SELECT id,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14 FROM accounts WHERE id=$1
		ON CONFLICT (account_id, repository) DO UPDATE SET
		 effective_mode=excluded.effective_mode, confirmed=excluded.confirmed, can_confirm=excluded.can_confirm,
		 confirm_token=excluded.confirm_token, requirements_json=excluded.requirements_json, notices_json=excluded.notices_json,
		 signing_host_ready=excluded.signing_host_ready, rules_mismatch=excluded.rules_mismatch,
		 rules_mismatch_reason=excluded.rules_mismatch_reason, login_check_matches=excluded.login_check_matches,
		 login_check_fresh=excluded.login_check_fresh, observed_at=excluded.observed_at
		WHERE merge_queue_release_status.observed_at <= excluded.observed_at`,
		account, repo, status.Gate, status.Confirmed, status.CanConfirm(), status.Binding, status.Needs, status.Notices,
		status.SigningHostReady, status.RulesMismatchReason != "", status.RulesMismatchReason, status.LoginCheckMatches, status.LoginCheckFresh, at)
	return err
}

// A committed action must never look as though it failed because its display could not be updated.
// The watchdog retries even when the caller has gone away.
func (e *Engine) refreshQueueStatus(ctx context.Context, k queueRepo) {
	if err := e.RefreshReleaseStatus(ctx, k.account, k.repo); err != nil && ctx.Err() == nil {
		log.Printf("refreshing merge queue release status: %v", err)
	}
}
