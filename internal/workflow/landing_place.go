package workflow

// The landing place (README, Test capacity). Several approved V1 runs of one repository can sit at
// their land step together, held or waiting for another; one is next. The server gives that one the
// repository's landing place (landing_places), and when full suites are requested, its suite goes
// before every waiting one. The place comes from what the server knows of the runs, so no run can
// take it by saying so: the claim on a repository's deploy is a name each run makes up, and runs
// that land do not always hold it. A run without a standing sign-off approval never gets it.
//
// A V2 run lands through the land service, under its own lease, and tests in its own container.

import (
	"cmp"
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// LandingQuiet is how long a landing place lasts after its run's last move or status report. A run
// that lands reports every few minutes; the longest silence it has is at the lock, where it waits for
// the one suite in progress and then runs its own, which even a loaded host does in less. A place
// that runs out too early costs the run its turn before the others, never its suite.
const LandingQuiet = 45 * time.Minute

const (
	landingPlacesEvery         = 5 * time.Second
	landingPlacesFallbackEvery = 60 * time.Second
)

// LandingPlaceRule is appended to a V1 run's land step, so saved workflows get it too.
const LandingPlaceRule = "Landing place: Intelligence gives one approved run of a repository at its land step the landing place, and if AGENTS.md requires a command that takes the host's full-suite lock, it " +
	"runs before every waiting one, including on a retry. Do not wrap such a command in a flock. " +
	"After waiting, check the base again and verify the diff tests required by AGENTS.md on the integrated result before pushing. " +
	"The place lasts until the run has landed or ended, and runs out 45 minutes after its last move or status report, so report status while you land. " +
	"If another run is to land first, say so: intelligence workflow status --run {{run}} --now '<what you wait for>' --waiting-on <its run id>. That gives the place up. Pass this rule to the worker that lands."

// landingRun is a run at its land step, or one that holds a landing place.
type landingRun struct {
	id, repo, status string
	account          int64
	atLand           bool
	approved         bool // its sign-off stands and is not held for another run (land_approvals)
	landed           bool // its change was pushed, by itself or by an automatic release, since it came to the land step
	waitingOn        string
	life             time.Time // its last move or status report
	approvedAt       time.Time
	waiters          int    // the runs at their land step that say they wait on it
	place            string // the unreleased place it holds, "" for none
}

// ends is why r's place is over ("" while it lasts), as landing_places.released_why has it.
func (r landingRun) ends(now time.Time) string {
	switch {
	case r.status == Succeeded || r.status == Failed || r.status == Canceled:
		return "ended"
	case r.landed:
		return "landed"
	case !r.atLand || !r.approved || uuidRe.MatchString(strings.ToLower(r.waitingOn)):
		return "gave_up"
	case r.status == Stalled || !now.Before(r.life.Add(LandingQuiet)):
		return "quiet"
	}
	return ""
}

// nextToLand is which of a repository's runs gets its free place: one that lasts, runs and waits for
// nothing. Of several, the one that most others say they wait on, then the one approved first.
func nextToLand(runs []landingRun, now time.Time) *landingRun {
	ready := slices.DeleteFunc(slices.Clone(runs), func(r landingRun) bool {
		return r.ends(now) != "" || r.status != Running || r.waitingOn != ""
	})
	if len(ready) == 0 {
		return nil
	}
	first := slices.MinFunc(ready, func(a, b landingRun) int {
		return cmp.Or(cmp.Compare(b.waiters, a.waiters), a.approvedAt.Compare(b.approvedAt), cmp.Compare(a.id, b.id))
	})
	return &first
}

type landingPlaceKey struct {
	account int64
	repo    string
}

func lockLandingPlace(ctx context.Context, tx pgx.Tx, account int64, repo string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('landing_places:' || $1::bigint || ':' || $2::text, 0))`, account, repo)
	return err
}

const landingRunsQuery = `SELECT r.id::text, r.account_id, r.status, coalesce(p.repo, ''), r.repo, r.host,
		coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = r.host AND o.directory = r.repo), ''),
		at.land AND r.finished_at IS NULL,
		a.run_id IS NOT NULL,
		EXISTS (SELECT 1 FROM workflow_run_events l WHERE l.run_id = r.id AND l.kind IN ('landed', 'land_landed') AND l.id > coalesce(came.id, 0)),
		btrim(r.activity_waiting_on), GREATEST(r.activity_updated_at, came.at, r.created_at), coalesce(a.approved_at, r.created_at),
		(SELECT count(*) FROM workflow_runs w JOIN workflow_versions wv USING (workflow_id, version)
			WHERE w.account_id = r.account_id AND w.finished_at IS NULL AND lower(btrim(w.activity_waiting_on)) = r.id::text
			AND wv.definition->'steps'->w.step->>'id' = $1),
		coalesce(p.id::text, '')
	FROM workflow_runs r
	JOIN workflow_versions v USING (workflow_id, version)
	CROSS JOIN LATERAL (SELECT coalesce(v.definition->'steps'->r.step->>'id' = $1, false) AS land) at
	LEFT JOIN landing_places p ON p.run_id = r.id AND p.released_at IS NULL
	LEFT JOIN land_approvals a ON a.run_id = r.id
	LEFT JOIN LATERAL (SELECT m.id, m.at FROM workflow_run_events m WHERE m.run_id = r.id AND m.to_step = r.step
		AND m.kind IN ('next', 'skip', 'back') ORDER BY m.id DESC LIMIT 1) came ON true
	WHERE (p.id IS NOT NULL OR (r.finished_at IS NULL AND r.runtime = $2 AND r.repo <> '' AND at.land))`

func collectLandingRuns(rows pgx.Rows) ([]landingRun, error) {
	var runs []landingRun
	var held, repo, host, origin string
	var r landingRun
	if _, err := pgx.ForEachRow(rows, []any{&r.id, &r.account, &r.status, &held, &repo, &host, &origin, &r.atLand, &r.approved, &r.landed,
		&r.waitingOn, &r.life, &r.approvedAt, &r.waiters, &r.place}, func() error {
		// a place keeps the repository it was given for, should the host's report of it change
		if r.repo = held; held == "" {
			r.repo, _ = repoIdentity(repo, host, origin)
		}
		runs = append(runs, r)
		return nil
	}); err != nil {
		return nil, err
	}
	return runs, nil
}

// ReconcileLandingPlaces ends the places that are over and gives each free one to the run that is
// next, sharded by (account_id, repo) so independent repositories settle without contending.
func (e *Engine) ReconcileLandingPlaces(ctx context.Context) error {
	rows, err := e.p.Query(ctx, landingRunsQuery+` ORDER BY r.id`, LandStepID, RuntimePaseo)
	if err != nil {
		return err
	}
	candidates, err := collectLandingRuns(rows)
	if err != nil {
		return err
	}
	seen := map[landingPlaceKey]bool{}
	keys := make([]landingPlaceKey, 0, len(candidates))
	for _, r := range candidates {
		k := landingPlaceKey{r.account, r.repo}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b landingPlaceKey) int {
		return cmp.Or(cmp.Compare(a.account, b.account), cmp.Compare(a.repo, b.repo))
	})
	for _, k := range keys {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			if err := lockLandingPlace(ctx, tx, k.account, k.repo); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, landingRunsQuery+` AND r.account_id = $3 ORDER BY r.id`, LandStepID, RuntimePaseo, k.account)
			if err != nil {
				return err
			}
			all, err := collectLandingRuns(rows)
			if err != nil {
				return err
			}
			var runs []landingRun
			for _, r := range all {
				if r.repo == k.repo {
					runs = append(runs, r)
				}
			}
			if len(runs) == 0 {
				return nil
			}
			return settleLandingPlace(ctx, tx, runs, e.Now())
		}); err != nil {
			return err
		}
	}
	return nil
}

// settleLandingPlace ends or renews the place of one repository, whose runs these are, and gives it
// if it is free.
func settleLandingPlace(ctx context.Context, tx pgx.Tx, runs []landingRun, now time.Time) error {
	for _, r := range runs {
		if r.place == "" {
			continue
		}
		if why := r.ends(now); why != "" {
			if _, err := tx.Exec(ctx, `UPDATE landing_places SET released_at = $2, released_why = $3 WHERE id = $1`, r.place, now, why); err != nil {
				return err
			}
			continue
		}
		_, err := tx.Exec(ctx, `UPDATE landing_places SET expires_at = $2 WHERE id = $1 AND expires_at <> $2`, r.place, r.life.Add(LandingQuiet))
		return err
	}
	r := nextToLand(runs, now)
	if r == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO landing_places (account_id, repo, run_id, held_at, expires_at) VALUES ($1, $2, $3, $4, $5)`,
		r.account, r.repo, r.id, now, r.life.Add(LandingQuiet))
	return err
}

// RunLandingPlaces keeps the landing places current until ctx ends, waking immediately on
// fleet.Changes when wired and keeping a slower safety fallback ticker.
func (e *Engine) RunLandingPlaces(ctx context.Context) {
	every := landingPlacesEvery
	var wake <-chan struct{}
	if e.Changes != nil {
		every = landingPlacesFallbackEvery
		var stop func()
		wake, stop = e.Changes.SubscribeMulti(
			[]string{fleet.LandingPlacesTopic(), fleet.WorkflowMapTopic()},
			[]string{"wfrun:"},
		)
		defer stop()
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
		if err := e.ReconcileLandingPlaces(ctx); err != nil && ctx.Err() == nil {
			log.Printf("workflow landing places: %v", err)
		}
		if err := e.NoteLiveTrains(ctx); err != nil && ctx.Err() == nil {
			log.Printf("workflow live trains: %v", err)
		}
	}
}
