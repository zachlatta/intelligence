package workflow

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Remove old agent-authored clock annotations; the status command owns the timestamp.
const activityTime = `(?:[01]?\d|2[0-3]):[0-5]\d(?::[0-5]\d)?`
const activityZone = `(?:UTC|GMT|[ECMP][DS]?T|[ECMP]T|JST|CET|CEST|BST|Z|[+-]\d\d:\d\d)`
const activityDate = `\d{4}-\d\d-\d\d[T ]+`
const activityMeridiem = `(?:AM|PM)`

// Only a complete trailing annotation is removed. Bare colon-separated numbers
// can be durations or versions, so they require a date, zone or meridiem.
var activityClock = regexp.MustCompile(`(?i)\s+(?:[·—(]\s*)?(?:` +
	`(?:since|at)\s+(?:` + activityDate + `)?` + activityTime + `(?:\s*` + activityMeridiem + `)?(?:\s*` + activityZone + `)?|` +
	activityDate + activityTime + `(?:\s*` + activityZone + `)?|` +
	activityTime + `\s*(?:` + activityMeridiem + `(?:\s*` + activityZone + `)?|` + activityZone + `)` +
	`)\s*\)?\.?$`)

func CleanActivity(line string) string {
	return strings.TrimSpace(activityClock.ReplaceAllString(line, ""))
}

// ActivityValues checks a status move's sentence, ETA and waiting-on, and returns the sentence without the clock time
// an agent typed at its end, and the ETA (nil when the move gives none).
func ActivityValues(m Move) (string, *time.Time, error) {
	line := strings.TrimSpace(m.Now)
	if line == "" || utf8.RuneCountInString(line) > 280 || strings.ContainsFunc(m.Now, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r)
	}) {
		return "", nil, bad("current activity must be one visible line of 1–280 characters")
	}
	var eta *time.Time
	if m.ETA != "" {
		at, err := time.Parse(time.RFC3339, m.ETA)
		if err != nil {
			return "", nil, bad("eta must be RFC3339")
		}
		eta = &at
	}
	line = CleanActivity(line)
	if line == "" {
		return "", nil, bad("current activity needs text before its clock annotation")
	}
	if err := plainStatus(line); err != nil {
		return "", nil, err
	}
	if len(m.WaitingOn) > 80 || strings.ContainsFunc(m.WaitingOn, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
	}) {
		return "", nil, bad("waitingOn must be one visible name of at most 80 bytes")
	}
	return line, eta, nil
}

// goesOn ends run runID's pause (status --paused), if it is paused: it moved, or was told to go on. A
// change of its status or step ends one by itself (the trigger workflow_runs_end_pause).
func goesOn(ctx context.Context, tx pgx.Tx, runID string) error {
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET paused_at = NULL WHERE id = $1 AND paused_at IS NOT NULL`, runID)
	return err
}

// Sum the median completed duration of each remaining machine step. Prefer this
// repository's samples per step, falling back to the same workflow's other repos.
// Missing history for any step leaves the ETA unknown rather than inventing time.
func historyETA(ctx context.Context, tx pgx.Tx, r run, at time.Time) (*time.Time, error) {
	var ids []string
	for i := r.Step; i < len(r.Def.Steps); i++ {
		if r.Def.Steps[i].Kind != KindSignoff {
			ids = append(ids, r.Def.Steps[i].ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	medians, err := stepMedians(ctx, tx, r, at, ids)
	if err != nil {
		return nil, err
	}
	var total float64
	for i := r.Step; i < len(r.Def.Steps); i++ {
		step := r.Def.Steps[i]
		if step.Kind == KindSignoff {
			continue
		}
		seconds, ok := medians[step.ID]
		if !ok {
			return nil, nil
		}
		remaining := seconds
		if i == r.Step {
			var elapsed float64
			if err := tx.QueryRow(ctx, `SELECT greatest(extract(epoch from ($3::timestamptz-started_at)),0)::double precision
 FROM workflow_run_step_visits WHERE run_id=$1 AND step=$2 AND ended_at IS NULL
 ORDER BY visit DESC LIMIT 1`, r.ID, i, at).Scan(&elapsed); err != nil && err != pgx.ErrNoRows {
				return nil, err
			}
			remaining -= elapsed
			if remaining < 0 {
				remaining = 0
			}
		}
		total += remaining
	}
	if total <= 0 {
		return nil, nil
	}
	eta := at.Add(time.Duration(total * float64(time.Second)))
	return &eta, nil
}

// stepMedians is, for each of ids, the median time a visit to that step took in r's workflow's
// runs that succeeded in the 30 days before at: only this repository's, when it has any for the
// step. A step without samples is missing. It is workflow_run_step_times's answer, computed in one
// query from those runs' own events: that view aggregates every run's visits before it can filter
// on a step's id (about 0.7 s a step in production).
func stepMedians(ctx context.Context, tx pgx.Tx, r run, at time.Time, ids []string) (map[string]float64, error) {
	rows, err := tx.Query(ctx, `WITH h AS MATERIALIZED (
 SELECT id, repo=$3 AS same_repo, version FROM workflow_runs
 WHERE workflow_id=$1 AND account_id=$5 AND id<>$6 AND status='succeeded'
 AND finished_at >= $4::timestamptz-interval '30 days' AND finished_at <= $4
), step_ids AS MATERIALIZED (
 SELECT v.version, (s.ord-1)::int AS step, coalesce(s.step->>'id', '') AS step_id
 FROM workflow_versions v, jsonb_array_elements(v.definition->'steps') WITH ORDINALITY AS s(step, ord)
 WHERE v.workflow_id=$1 AND v.version IN (SELECT version FROM h) AND coalesce(s.step->>'id', '') = ANY($2)
), moves AS (
 SELECT h.id, h.same_repo, h.version, e.at,
  CASE WHEN e.kind='workspace' THEN 0 WHEN e.kind IN ('next','skip','back') THEN e.to_step END AS entered,
  lead(e.at) OVER (PARTITION BY e.run_id ORDER BY e.id) AS left_at
 FROM workflow_run_events e JOIN h ON h.id=e.run_id
 WHERE e.kind IN ('workspace','next','skip','back','done','fail','cancel')
), spent AS MATERIALIZED (
 SELECT same_repo, version, entered AS step, extract(epoch from sum(left_at-at))::double precision AS seconds
 FROM moves WHERE entered IS NOT NULL
 GROUP BY id, same_repo, version, entered HAVING bool_and(left_at IS NOT NULL)
)
SELECT i.step_id, coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY s.seconds) FILTER (WHERE s.same_repo),
 percentile_cont(0.5) WITHIN GROUP (ORDER BY s.seconds))
FROM spent s JOIN step_ids i ON i.version=s.version AND i.step=s.step GROUP BY i.step_id`,
		r.WorkflowID, ids, r.Repo, at, r.Account, r.ID)
	if err != nil {
		return nil, err
	}
	medians := map[string]float64{}
	var id string
	var seconds float64
	if _, err := pgx.ForEachRow(rows, []any{&id, &seconds}, func() error { medians[id] = seconds; return nil }); err != nil {
		return nil, err
	}
	return medians, nil
}

// refreshActivity follows lifecycle changes without pretending the orchestrator
// reported a new activity line. Agent ETAs survive transitions and human waits;
// the read projection hides them while waiting and restores them after a reply.
func (e *Engine) refreshActivity(ctx context.Context, tx pgx.Tx, r run) error {
	var eta *time.Time
	var estimated bool
	var line string
	if err := tx.QueryRow(ctx, `SELECT activity_eta,activity_eta_estimated,current_activity FROM workflow_runs WHERE id=$1`, r.ID).Scan(&eta, &estimated, &line); err != nil {
		return err
	}
	live := r.Status == Running || r.Status == Waiting || r.Status == ParkedSignoff || r.Status == Stalled
	waiting := ""
	if r.Status == Queued && r.ResumeQueuedAt != nil {
		// Another message may have queued this wake before the run it
		// waited for ended. Keep the target for its land or end notice.
		if err := tx.QueryRow(ctx, `SELECT CASE WHEN EXISTS (`+waitedRunSQL+`) THEN r.activity_waiting_on ELSE '' END
			FROM workflow_runs r WHERE r.id=$1`, r.ID).Scan(&waiting); err != nil {
			return err
		}
	} else if live && waitsOnPerson(r) {
		target, err := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
		if err != nil {
			return err
		}
		waiting = target.WaitingOn
	} else if live {
		modelWait, err := hasOpenModelWait(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		if modelWait {
			waiting = ModelQuotaWaitingOn
		}
	}
	if waiting != "" || !live {
		if estimated {
			eta = nil
			estimated = false
		}
	} else if line != "" && (eta == nil || estimated) {
		var err error
		eta, err = historyETA(ctx, tx, r, e.Now())
		if err != nil {
			return err
		}
		estimated = eta != nil
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET activity_eta=$2,activity_eta_estimated=$3,activity_waiting_on=$4 WHERE id=$1`, r.ID, eta, estimated, waiting)
	return err
}
