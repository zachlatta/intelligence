package secretbroker

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// queueModes are the merge queue's modes, lowest first. Any other value counts as the lowest.
var queueModes = []string{"off", "shadow", releaseMode}

// ReleaseStates is ReleaseConfig.State for one repository: it reads the merge queue's settings, the
// release and its lease in one statement, as the broker's own database role. branch is the engine's: a
// release that is still being assembled has no branch of its own yet.
func ReleaseStates(db *pgxpool.Pool, account int64, repo, branch string) func(ctx context.Context, trainID string) (ReleaseState, error) {
	return func(ctx context.Context, trainID string) (ReleaseState, error) {
		if !isUUID(trainID) {
			return ReleaseState{}, ErrBadRequest
		}
		s := ReleaseState{Mode: queueModes[0]}
		var set, file string
		// A lease counts while it is not released, and belongs to this very release.
		err := db.QueryRow(ctx, `SELECT s.mode, s.file_mode, s.stopped, coalesce(s.land_binding, ''),
				coalesce(s.land_confirmed_write = s.updated_at, false) AND s.land_confirmed_at IS NOT NULL AND s.land_seal IS NOT NULL AND s.land_binding IS NOT NULL,
				coalesce(t.id::text, ''), coalesce(t.release_phase, ''), coalesce(t.command_id::text, ''), coalesce(t.release_epoch::text, ''),
				coalesce(t.release_lease::text, ''), coalesce(l.expires_at, '0001-01-01 00:00:00+00'::timestamptz), coalesce(t.repo, ''),
				coalesce(t.release_build->'Rules'->>'Branch', ''), coalesce(t.host, ''), coalesce(t.base_sha, ''), coalesce(t.tip_sha, '')
			FROM repo_queue_settings s
			LEFT JOIN repo_merge_trains t ON t.id = $3 AND t.account_id = s.account_id AND t.repo = s.repo AND t.state = 'releasing'
			LEFT JOIN repo_land_leases l ON l.id = t.release_lease AND l.train_id = t.id AND l.account_id = t.account_id AND l.repo = t.repo AND l.released_at IS NULL
			WHERE s.account_id = $1 AND s.repo = $2`, account, repo, trainID).
			Scan(&set, &file, &s.Stopped, &s.Binding, &s.Confirmed, &s.TrainID, &s.Phase, &s.Command, &s.Epoch, &s.Lease, &s.LeaseUntil,
				&s.Repo, &s.Branch, &s.Host, &s.Base, &s.Tip)
		if errors.Is(err, pgx.ErrNoRows) {
			return s, nil // no merge queue: nothing lands
		}
		if err != nil {
			return ReleaseState{}, err
		}
		s.Mode = queueModes[max(0, min(slices.Index(queueModes, set), slices.Index(queueModes, file)))]
		if s.Phase == "assembling" && s.Branch == "" {
			s.Branch = branch
		}
		return s, nil
	}
}
