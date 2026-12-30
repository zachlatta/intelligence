package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// untoldRelease matches the handed-over changes whose outcome the queue still has to tell of: delivered
// (on the branch, its deployment not verified yet), or how the request ended. The index
// repo_land_requests_untold has the same words.
const untoldRelease = `handover IS NOT NULL AND (status <> 'landing' OR landed_sha <> '')
	AND release_told <> CASE WHEN status = 'landing' THEN 'delivered' ELSE status END`

const toldDelivered = "delivered"

type releaseOutcome struct {
	ID                            int64
	RunID, Train                  string
	Step                          int
	Outcome, Base, Landed, Detail string
	Lease                         bool
	Title, Host, Repo             string
	Container                     bool
	Tries                         int
	ToldRange                     string // what it was told to push before, by itself
}

// releaseToldRange is releaseOutcome.ToldRange of the request q.
const releaseToldRange = `coalesce((SELECT d.land_range FROM repo_land_requests d WHERE d.run_id = q.run_id AND d.handover IS NULL AND d.status = 'uncertain' ORDER BY d.id DESC LIMIT 1),
	(SELECT substring(u.text from '[0-9a-f]{40,64}\.\.[0-9a-f]{40,64}') FROM workflow_run_events u WHERE u.run_id = q.run_id AND u.kind IN ('land_reserved', 'land_unshared') ORDER BY u.id DESC LIMIT 1), '')`

// reached says the change is, or may be, on the branch: its release was sent.
func (o releaseOutcome) reached() bool { return o.Landed != "" || o.Lease }

// tellTrains tells runs what became of the changes they handed over. A change's own run is woken when
// it landed, failed or was left out; the runs of the changes that go on without it hear that it is out;
// and the other runs on the repository hear that its branch moved. It is a step of its own, after the
// release's records are saved and with no lock of theirs held, so no run can hold a release up. What
// is still to be told is in the database, so it survives a restart. A change's own run is told in the
// transaction that marks it. The others are not: a crash in between can lose the note that the branch
// moved, or repeat the one that a change is out.
func (e *Engine) tellTrains(ctx context.Context, k queueRepo, a trainAuthority) error {
	key := trainSubject{k: k, id: "tell"}
	if _, busy := a.sampling.active.LoadOrStore(key, true); busy {
		return nil // the next pass tells what this one does not
	}
	defer a.sampling.active.Delete(key)
	rows, err := e.p.Query(ctx, `SELECT q.id, q.run_id::text, coalesce(q.train_id::text, ''), q.step,
			CASE WHEN q.status = 'landing' THEN 'delivered' ELSE q.status END, coalesce(q.base_sha, ''), coalesce(q.landed_sha, ''), q.detail,
			q.lease_id IS NOT NULL, coalesce(nullif(btrim(r.task_summary), ''), r.title), r.host, r.repo,
			coalesce(t.runtime = 'container', false), q.release_tries, `+releaseToldRange+`
		FROM (SELECT * FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND `+untoldRelease+` ORDER BY id LIMIT 200) q
		JOIN workflow_runs r ON r.id = q.run_id
		LEFT JOIN repo_merge_trains t ON t.id = q.train_id
		ORDER BY q.id`, k.account, k.repo)
	if err != nil {
		return err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[releaseOutcome])
	if err != nil {
		return err
	}
	var trains []string
	members := map[string][]releaseOutcome{}
	for _, o := range all {
		group := o.Train
		if group == "" {
			group = o.RunID // it was in no release yet
		}
		if members[group] == nil {
			trains = append(trains, group)
		}
		members[group] = append(members[group], o)
	}
	var errs []error
	for _, train := range trains {
		if err := e.tellTrain(ctx, k, members[train]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// tellTrain tells of the outcomes of one release's changes.
func (e *Engine) tellTrain(ctx context.Context, k queueRepo, all []releaseOutcome) error {
	var delivered, dropped []releaseOutcome
	for _, o := range all {
		switch {
		case o.Outcome == toldDelivered:
			delivered = append(delivered, o)
		case !o.reached():
			dropped = append(dropped, o)
		}
	}
	if len(delivered) > 0 {
		if err := e.tellDelivered(ctx, k, delivered); err != nil {
			return err
		}
	}
	var errs []error
	if len(dropped) > 0 && dropped[0].Train != "" {
		if err := e.tellSurvivors(ctx, k, dropped); err != nil {
			return err // and the changes that are out stay untold: the next pass tells both
		}
	}
	for _, o := range all {
		if o.Outcome == toldDelivered {
			continue
		}
		what, text := o.words(titles(all, func(other releaseOutcome) bool { return other.ID != o.ID && other.Outcome == o.Outcome && o.reached() }))
		if err := e.tellHandover(ctx, k, o.RunID, o.Step, true, what, text, func(tx pgx.Tx) (bool, error) {
			tag, err := tx.Exec(ctx, `UPDATE repo_land_requests SET release_told = $2 WHERE id = $1 AND status = $2 AND release_told <> $2`, o.ID, o.Outcome)
			return tag.RowsAffected() == 1, err
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// words is what o's own run is told; with are the titles of the changes that share its outcome.
func (o releaseOutcome) words(with string) (what, text string) {
	beside := ""
	if with != "" {
		beside = ", with " + with
	}
	detail := strings.TrimSuffix(strings.TrimSpace(o.Detail), ".")
	report := fmt.Sprintf("Report it: ask Zach with intelligence workflow ask --run %s (blocked by: other), with this and what you think should happen.", o.RunID)
	switch {
	case o.Outcome == landLanded && o.Container:
		return "Landed in a release", fmt.Sprintf("Your change landed in the release %s%s (%s). "+
			"Carry on with the rest of this step, then intelligence workflow next --run %s.", shortSha(o.Landed), beside, detail, o.RunID)
	case o.Outcome == landLanded:
		return "Landed in a release", fmt.Sprintf("Your change landed in the release %s%s, and the deployment is verified (%s). "+
			"Carry on with the rest of this step, then intelligence workflow next --run %s.", shortSha(o.Landed), beside, detail, o.RunID)
	case o.Landed != "":
		return "Release failed after it landed", fmt.Sprintf("The release %s has your change%s. It is on the base branch, and it failed: %s. "+
			"The merge queue is stopped, and nothing was taken back. %s", shortSha(o.Landed), beside, detail, report)
	case o.Lease:
		return "Release outcome unknown", fmt.Sprintf("The release with your change%s stopped while it was being sent: %s. "+
			"It may or may not be on the base branch: do not land the change again before you know. %s", beside, detail, report)
	}
	left := fmt.Sprintf("The merge queue left your change out, and pushed nothing of it: %s. ", detail)
	again := fmt.Sprintf("intelligence workflow land --run %s", o.RunID)
	switch {
	case o.Outcome == runner.LandReviewNeeded:
		return "The review runs again before the land", left + "The sign-off stays. Run " + again + " again: it says how the review runs again."
	case o.Outcome == landCanceled:
		return "Left out of the release", left + "Run " + again + " again: it lands from here, through the queue or the ordinary way, or says what is missing."
	case o.Tries >= maxTrainRetries:
		return "Left out of the release", left + "Nothing shows that the change is at fault. Run " + again + " again: it lands the ordinary way."
	case strings.HasPrefix(detail, runner.PlanOnMain):
		if o.ToldRange != "" {
			return "Already on the base branch", left + "This run was told to push it before. Only if that push went through, report it: intelligence workflow landed --run " + o.RunID +
				" --range " + o.ToldRange + ". If it was refused, report nothing: another landing brought the change. Then carry on with the step."
		}
		return "Already on the base branch", left + "Another landing brought it, as this run was not told to push it. Check that the base branch has what this run should deliver, " +
			"name the run that landed it if it is another one (intelligence workflow landed --run " + o.RunID + " --by <run id>), and carry on with the step."
	}
	return "Left out of the release", left + "Fix what that says, then run " + again + " again. " +
		"A commit that changes needs a new sign-off first. An urgent change can go around the queue once its bot takes it out with a reason: " +
		"intelligence bot queue remove --run " + o.RunID + " --why '<why>'."
}

func titles(all []releaseOutcome, keep func(releaseOutcome) bool) string {
	var out []string
	for _, o := range all {
		if keep(o) {
			out = append(out, "“"+oneLine(o.Title)+"”")
		}
	}
	return listOf(out, 5)
}

// listOf is names in a sentence, the first most of them.
func listOf(names []string, most int) string {
	if len(names) > most {
		names = append(slices.Clone(names[:most]), fmt.Sprintf("%d more", len(names)-most))
	}
	if n := len(names); n > 1 {
		return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
	return strings.Join(names, "")
}

// tellDelivered tells the other live runs on the repository, once, that a release moved its branch.
func (e *Engine) tellDelivered(ctx context.Context, k queueRepo, all []releaseOutcome) error {
	ids := make([]int64, len(all))
	for i, o := range all {
		ids[i] = o.ID
	}
	tag, err := e.p.Exec(ctx, `UPDATE repo_land_requests SET release_told = 'delivered' WHERE id = ANY($1) AND release_told = ''`, ids)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	first := all[0]
	n := landNotice{account: k.account, runID: first.RunID, title: first.Title, repo: first.Repo, host: first.Host,
		base: first.Base, landed: first.Landed, filesUnknown: true}
	if len(all) > 1 {
		n.title = fmt.Sprintf("a release of %d changes: %s", len(all), titles(all, func(releaseOutcome) bool { return true }))
	}
	e.tellSiblingsBestEffort(ctx, n)
	return nil
}

// tellSurvivors tells the runs whose changes shared a release with dropped, and go on, that it is out.
func (e *Engine) tellSurvivors(ctx context.Context, k queueRepo, dropped []releaseOutcome) error {
	rows, err := e.p.Query(ctx, `SELECT q.run_id::text, q.step FROM repo_land_requests q
		WHERE q.account_id = $1 AND q.repo = $2 AND q.handover IS NOT NULL AND q.status = 'landing' AND q.landed_sha = ''
		  AND (q.train_id = $3 OR EXISTS (SELECT 1 FROM repo_merge_train_items i WHERE i.train_id = $3 AND i.run_id = q.run_id))
		ORDER BY q.id`, k.account, k.repo, dropped[0].Train)
	if err != nil {
		return err
	}
	type survivor struct {
		RunID string
		Step  int
	}
	left, err := pgx.CollectRows(rows, pgx.RowToStructByPos[survivor])
	if err != nil {
		return err
	}
	var out []string
	for _, o := range dropped {
		out = append(out, fmt.Sprintf("“%s” (%s)", oneLine(o.Title), strings.TrimSuffix(strings.TrimSpace(o.Detail), ".")))
	}
	text := "The merge queue left out " + listOf(out, 5) + ". Your change stays in line and goes on without " +
		map[bool]string{true: "it", false: "them"}[len(out) == 1] + ". There is nothing to do: a message will say when it lands."
	for _, s := range left {
		if err := e.tellHandover(ctx, k, s.RunID, s.Step, false, "Another change left your release", text, func(tx pgx.Tx) (bool, error) { return true, nil }); err != nil {
			return err
		}
	}
	return nil
}

// tellHandover tells runID's orchestrator what, in a transaction with mark, which says whether it is
// still to be told. wake is for the outcome a run waits for: it has a stalled run, or one waiting for
// its model, go on. A paused run stays paused. A run that ended or left the step is told nothing.
func (e *Engine) tellHandover(ctx context.Context, k queueRepo, runID string, step int, wake bool, what, text string, mark func(pgx.Tx) (bool, error)) error {
	ctx = withServiceMove(ctx)
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, k.account, runID)
		if err != nil {
			return err
		}
		if due, err := mark(tx); err != nil || !due {
			return err
		}
		var paused bool
		if err := tx.QueryRow(ctx, "SELECT paused_at IS NOT NULL FROM workflow_runs WHERE id = $1", r.ID).Scan(&paused); err != nil {
			return err
		}
		if r.Step != step || r.Orchestrator == "" {
			return nil
		}
		if wake && !paused && serviceCanTell(r) {
			if err := e.wakeForService(ctx, tx, &r, "Resumed: the merge queue finished with its change."); err != nil {
				return err
			}
			return e.sendInput(ctx, tx, r, "message", what, text, nil)
		}
		err = e.MessageTx(withLandNotice(ctx), tx, k.account, r.ID, what, text)
		var over *Refusal
		if errors.As(err, &over) {
			return nil // it ended, or is starting: there is nobody to tell
		}
		return err
	})
}
