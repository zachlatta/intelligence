package workflow

// Sibling lands and stale branches (README, Workflows, Sibling lands and stale branches). On
// 2026-12-06 five runs worked on one repository at once; one landed a repo-wide rename, and another
// kept building on the old tree for 41 minutes, then its Meets gate spent 25 minutes on the full
// test suite before sending it back only to rebase, and the rebase and retest took 38 more: about an
// hour of a five-hour run. Claims cover shared deliverables, but nothing told a run that a sibling
// had moved main under it. So:
//
//   - when a run lands on its repository's main (the V2 land service lands it, or a V1 run reports
//     the push it made with `intelligence workflow landed`), Intelligence tells each other live run
//     on that repository, waking active builders, the landed range, how many files changed and
//     what was renamed or moved, so its builder rebases during the build;
//   - the gates before the one that rebases (Meets and Fits in the starting workflow) check the
//     base first (`intelligence workflow base-check`, and next or skip into them): a
//     branch that lacks a rename of paths it changes goes back to its build step for a rebase at
//     once, before testing, as does any stale branch in a workflow with no step that
//     rebases.
//   - a branch that only conflicts with main or is far behind stays at such a gate when a later step
//     rebases (rebaseLater). On 2026-12-07 one repository had 26 runs in a day: five stale
//     send-backs cost their builders 18 to 85 minutes each, and the runs rebased again at Up to
//     date with main anyway, since main moved on meanwhile. So the gate reviews the run's own change
//     against its merge base, skips the diff tests, and leaves the one rebase to that step; a
//     back from the gate on content carries the rebase too.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/runner"
)

// LandReport is a push to the base branch a run made itself, as `intelligence workflow landed`
// reads it in the run's worktree: the range, how many files it changed, and its renames and moves.
type LandReport struct {
	Base    string   `json:"base"`
	Landed  string   `json:"landed"`
	Files   int      `json:"files"`
	Renamed []string `json:"renamed,omitempty"` // "old → new"

	known bool // on record already: nobody is told of it again
}

// maxNoticeRenames bounds the renames a notice lists; the rest are counted.
const maxNoticeRenames = 20

// BaseCheckRule is appended to each gate that checks the base (baseCheckGate) at runtime, so saved
// workflows get it too.
const BaseCheckRule = "Stale branches: before testing in this gate, the checker runs intelligence workflow base-check --run {{run}} in the run's worktree. " +
	"It takes seconds: it fetches origin and reads whether the branch conflicts with the base branch, lacks a rename or move of paths it changes, or is far behind. " +
	"When a later step rebases on main (Up to date with main, or the land step), a branch that only conflicts or is far behind is not sent back: " +
	"the checker reviews the run's own change against its merge base (git diff $(git merge-base HEAD origin/main)), passes or blocks on its content only, " +
	"skips the diff tests and says so in its report. The later step verifies the tests required by AGENTS.md on the integrated change. A back from this gate carries the rebase too. " +
	"A branch that lacks a rename or move of paths it changes, or any stale branch when no later step rebases, goes back to its build step for a rebase at once; " +
	"the checker then runs no tests, reports that, and ends its turn. " +
	"next and skip into this gate check the same. Pass this rule to the checker."

// LandReportRule is appended to the land step at runtime, so saved workflows get it too.
const LandReportRule = "Sibling runs: if this run pushes to the base branch itself (the merge queue did not take its change), note the base branch's commit just before the push " +
	"(git rev-parse origin/main after fetching) and, right after a successful push, report it from the worktree: " +
	"intelligence workflow landed --run {{run}} --range <that commit>..<the pushed commit>. " +
	"Intelligence then tells active builders on this repository through their orchestrators. Pass this rule to the worker that pushes."

// rebaseStep says step s is where a run rebases on main itself: the starting workflow's Up to date
// with main (id main), or its land step.
func rebaseStep(s Step) bool { return s.ID == "main" || s.ID == LandStepID }

// workStep says s is a step where a run builds, so every land on its repository is news to it.
func workStep(s Step) bool { return (s.Kind == KindStep || s.Kind == "") && !rebaseStep(s) }

// baseCheckGate says step i of d is a gate that checks the base before testing: a gate
// before the step that rebases on main or lands. That step and the gates after it rebase as their
// work, so a stale base is not a reason to send them back.
func baseCheckGate(d Definition, i int) bool {
	if i < 0 || i >= len(d.Steps) || d.Steps[i].Kind != KindGate {
		return false
	}
	for _, s := range d.Steps[:i+1] {
		if rebaseStep(s) {
			return false
		}
	}
	return true
}

// rebaseLater says a stale branch (c) at step i of d stays for review rather than going back: i is a
// gate that checks the base, a later step rebases on main, and main renamed or moved no path the
// branch changes (that changes what the gate reviews). It returns that later step.
func rebaseLater(d Definition, i int, c runner.BaseCheck) (int, bool) {
	if !baseCheckGate(d, i) || len(c.Renamed) > 0 {
		return -1, false
	}
	for j := i + 1; j < len(d.Steps); j++ {
		if rebaseStep(d.Steps[j]) {
			return j, true
		}
	}
	return -1, false
}

// staleReviewedPrefix starts the base_check event of a stale branch a gate reviews as it is; a back
// from that gate finds it to carry the rebase (staleReviewed).
const staleReviewedPrefix = "Stale, reviewed as it is: "

// staleReviewedText is the base_check event of a stale branch (c) a gate reviews as it is; at is the
// step that rebases.
func staleReviewedText(d Definition, at int, c runner.BaseCheck) string {
	return staleReviewedPrefix + staleFacts(c) + fmt.Sprintf("%s the gate reviews it against its merge base and skips the diff tests; step %d (%s) rebases it once.",
		staleReviewedThen, at+1, d.Steps[at].Title)
}

// staleReviewedThen ends the facts in a staleReviewedText.
const staleReviewedThen = ". Not sent back:"

// staleFacts is how a stale branch stands, without what to do about it.
func staleFacts(c runner.BaseCheck) string {
	s := fmt.Sprintf("%s is %d %s behind %s (%s)", shortSha(c.Head), c.Behind, plural(c.Behind, "commit", "commits"), c.BaseRef, shortSha(c.Base))
	if len(c.Conflicts) > 0 {
		n := min(len(c.Conflicts), 20)
		s += "; merging it with " + c.BaseRef + " conflicts in " + strings.Join(c.Conflicts[:n], ", ")
		if len(c.Conflicts) > n {
			s += fmt.Sprintf(" and %d more", len(c.Conflicts)-n)
		}
	}
	return s
}

// reviewAsIs is what a gate that keeps a stale branch (c) for review is told; at is the step that
// rebases.
func reviewAsIs(d Definition, at int, c runner.BaseCheck) string {
	return fmt.Sprintf("Stale, reviewed as it is: %s. This gate does not send it back: step %d (%s) rebases it once, resolves and runs the tests required by AGENTS.md. "+
		"The checker reviews the run's own change against its merge base (git diff $(git merge-base HEAD %s)), passes or blocks on its content only, "+
		"and must skip the diff tests and say so in its report. If it blocks, the back carries the rebase too.",
		staleFacts(c), at+1, d.Steps[at].Title, c.BaseRef)
}

// staleReviewed is the base check of the stale branch r's gate kept for review since the run last
// entered it, if its latest check since then is one.
func staleReviewed(ctx context.Context, tx pgx.Tx, r run) (string, bool, error) {
	var text string
	err := tx.QueryRow(ctx, `SELECT text FROM workflow_run_events
		WHERE run_id = $1 AND kind = 'base_check' AND step = $2
		AND id > coalesce((SELECT max(id) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('next', 'skip', 'back') AND to_step = $2), 0)
		ORDER BY id DESC LIMIT 1`, r.ID, r.Step).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	detail, ok := strings.CutPrefix(text, staleReviewedPrefix)
	detail, _, _ = strings.Cut(detail, staleReviewedThen)
	return detail, ok, nil
}

// withRebase is a back's why from a gate that reviewed a stale branch as it is: the rebase goes in
// the same trip.
func withRebase(why, detail string) string {
	return strings.TrimSpace(why) + "\n\nRebase in the same trip: the gate reviewed this branch as it was, stale (" + strings.TrimSpace(detail) + "). " +
		"Fetch origin and rebase on its base branch (git fetch origin, then git rebase origin/main), resolve, and run the tests along with the fix, so the run comes back once."
}

// stepRules are the rules StepMessage appends for what step i of d is.
func stepRules(d Definition, i int, v Vars) string {
	var rules string
	switch {
	case baseCheckGate(d, i):
		rules = "\n\n" + v.fill(BaseCheckRule)
	case d.Steps[i].ID == LandStepID && !d.IsV2(): // a V2 run's land service reports its lands
		rules = "\n\n" + v.fill(LandApprovalRule) + "\n\n" + v.fill(LandReportRule) + "\n\n" + v.fill(LandingPlaceRule) + "\n\n" +
			v.fill(LandedElsewhereRule) + "\n\n" + v.fill(LiveCheckRule)
	case d.Steps[i].Kind == KindSignoff:
		rules = "\n\n" + v.fill(SignoffHoldRule)
	}
	if landChecksStep(d, i) {
		rules += "\n\n" + v.fill(LandChecksRule)
	}
	if d.IsV2() {
		rules += v2StepRules(d, i, v)
		if d.Steps[i].ID == LandStepID && v.Repo != "" {
			rules += "\n\n" + v.fill(LiveCheckRule)
		}
	} else if v.GateReviews && d.Steps[i].Kind == KindGate {
		rules += "\n\n" + strings.ReplaceAll(v.fill(V1GateRule), "{{gate}}", d.Steps[i].ID)
	}
	return rules
}

// RemoteKey is a git remote's repository as the land service names it (landRepoKey): https, ssh
// and scp-like remotes of one repository are one.
func RemoteKey(remote string) (string, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", false
	}
	if !strings.Contains(remote, "://") {
		// scp-like: [user@]host:owner/name(.git)
		host, p, ok := strings.Cut(remote, ":")
		if !ok || strings.Contains(host, "/") {
			return "", false
		}
		if _, h, ok := strings.Cut(host, "@"); ok {
			host = h
		}
		remote = "https://" + host + "/" + strings.TrimPrefix(p, "/")
	} else if u, err := url.Parse(remote); err == nil && (u.Scheme == "ssh" || u.Scheme == "git" || u.Scheme == "http" || u.Scheme == "https") {
		remote = "https://" + u.Hostname() + u.Path
	}
	k, err := landRepoKey(remote)
	return k, err == nil
}

// repoIdentity is the repository a run works on (its repo, on host, whose origin the host reports),
// as the runs of one repository are found by, and how to show it. A V2 run's repo is its URL; a
// V1 run's is a checkout, known by its origin, or else by its host and directory.
func repoIdentity(repo, host, origin string) (key, shown string) {
	if k, ok := RemoteKey(origin); ok {
		return k, k
	}
	if k, ok := RemoteKey(repo); ok {
		return k, k
	}
	dir := path.Clean(repo)
	return "path:" + host + ":" + dir, dir
}

// landNotice is a land other live runs on the repository are told of.
type landNotice struct {
	account      int64
	runID, title string
	repo, host   string
	base, landed string
	files        int
	renamed      []string
	filesUnknown bool // a runner too old to count them
	revert       bool
}

type landNoticeKey struct{}

// withLandNotice marks the notice that another run landed. Every run on the repository gets it, so a
// paused one stays paused: it is news, not a word to go on.
func withLandNotice(ctx context.Context) context.Context {
	return context.WithValue(ctx, landNoticeKey{}, true)
}

func landNoticeFrom(ctx context.Context) bool {
	v, _ := ctx.Value(landNoticeKey{}).(bool)
	return v
}

// liveNoticeStatuses are the runs a notice reaches: they have an orchestrator that can act on it.
const liveNoticeStatuses = "('" + Running + "','" + Waiting + "','" + Stalled + "','" + WaitingGateway + "','" + WaitingQuota + "','" +
	WaitingBudget + "','" + ParkedSignoff + "')"

// noticeReachesSQL is true of a run (alias r) that a notice reaches: a live one, or one queued to go
// on, whose saved prompt takes the notice.
const noticeReachesSQL = `(r.status IN ` + liveNoticeStatuses + ` OR (r.status = '` + Queued + `' AND r.resume_queued_at IS NOT NULL))`

// tellSiblings tells the other live runs on n's repository that can use it, each in a transaction of its own, records on
// the landing run whom it told, and returns how many it told and on which repository.
//
// The query picks the runs. A run at a work step hears of every land. One at a gate, at the step that rebases or at a
// sign-off hears only of files that were renamed or moved, which may be ones it changes: otherwise the gate checks the
// base itself, and each notice is a turn of its orchestrator's model. One at its land step rebases as it lands, so it
// hears only when it waits on an open ask. A run that waits on the landing run (status --waiting-on, as a refused ask
// about its claim says: claim_wait.go) hears whatever its step.
//
// Of the picked runs, one that is paused, stalled, held or waiting on another live run is not woken, renames or not: it
// keeps its state, and the notice goes into its own history (quietLandNotice), or with the undelivered mail of a stalled
// run that has some (holdNotice). It counts as told: the landing run records every run that has the notice.
//
// A run waiting on an ask at its land step is woken to act on the notice
// (tellOpenAsk): on 2026-12-08 such a run asked Zach whether to fix a failing image build that a
// sibling fixed and landed eight minutes later, and its ask sat for 2 h 29 min after that.
func (e *Engine) tellSiblings(ctx context.Context, n landNotice) (int, string, error) {
	ctx = withLandNotice(withServiceMove(ctx))
	var origin string
	if err := e.p.QueryRow(ctx, `SELECT coalesce(max(origin_url), '') FROM host_repositories WHERE host = $1 AND directory = $2`,
		n.host, n.repo).Scan(&origin); err != nil {
		return 0, "", err
	}
	key, shown := repoIdentity(n.repo, n.host, origin)
	rows, err := e.p.Query(ctx, `SELECT r.id::text, r.repo, r.host,
		coalesce((SELECT max(h.origin_url) FROM host_repositories h WHERE h.host = r.host AND h.directory = r.repo), '')
		FROM workflow_runs r JOIN workflow_versions v USING (workflow_id, version)
		WHERE r.account_id = $1 AND r.id::text <> $2 AND r.repo <> '' AND r.orchestrator_id <> '' AND coalesce(v.definition->>'driver', '') <> 'direct' AND `+noticeReachesSQL+`
		AND (lower(btrim(r.activity_waiting_on)) = $2
			OR CASE WHEN v.definition->'steps'->r.step->>'id' = $3 THEN r.status = $4
				ELSE $5 OR v.definition->'steps'->r.step->>'id' IS DISTINCT FROM 'main' AND coalesce(v.definition->'steps'->r.step->>'kind', $6) = $6 END)
		ORDER BY r.created_at LIMIT 500`, n.account, n.runID, LandStepID, Waiting, len(n.renamed) > 0, KindStep)
	if err != nil {
		return 0, "", err
	}
	type sibling struct {
		id, repo, host, origin string
	}
	sibs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sibling, error) {
		var s sibling
		return s, row.Scan(&s.id, &s.repo, &s.host, &s.origin)
	})
	if err != nil {
		return 0, "", err
	}
	what, text := noticeText(n, shown)
	// History-only notices bypass messageLocked, so check the text on both paths.
	if err := agenttext.Validate(what + "\n" + text); err != nil {
		return 0, shown, bad("%s", err)
	}
	var told []string
	var errs []error
	for _, s := range sibs {
		if k, _ := repoIdentity(s.repo, s.host, s.origin); k != key {
			continue
		}
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			// a run waiting on this one (status --waiting-on, as a refused ask about its claim says)
			// stops waiting with the notice, so the stall watchdog watches it again, and one paused for
			// it goes on
			r, err := e.lockQueueAndRun(ctx, tx, n.account, s.id)
			if err != nil {
				return err
			}
			if err := r.notFixed(); err != nil {
				return err
			}
			waited, err := tx.Exec(ctx, `UPDATE workflow_runs SET activity_waiting_on = '', paused_at = NULL WHERE id::text = $1 AND lower(btrim(activity_waiting_on)) = $2`, s.id, n.runID)
			if err != nil {
				return err
			}
			if onLandStep(r) && r.Status == Waiting {
				return e.tellOpenAsk(ctx, tx, n.account, s.id, what, text)
			}
			if waited.RowsAffected() > 0 {
				r.Waits = true
			} else if r.Status == Stalled && r.ContinuedRun != "" {
				// Keep the notice with any undelivered mail for the next real input.
				return e.holdNotice(ctx, tx, r, "message", what, what+":\n\n"+text)
			} else if quiet, err := quietLandNotice(ctx, tx, r, len(n.renamed) > 0); err != nil {
				return err
			} else if quiet {
				facts, _, _ := strings.Cut(text, "\n\n")
				return e.event(ctx, tx, r, "land_notice", nil, nil, what+": "+facts)
			}
			return e.messageLocked(ctx, tx, r, what, text)
		})
		var ref *Refusal
		switch {
		case err == nil:
			told = append(told, s.id)
		case errors.As(err, &ref), errors.Is(err, ErrNotFound):
			// it ended or moved meanwhile: nothing to tell
		default:
			errs = append(errs, err)
		}
	}
	if len(told) > 0 {
		at := shortSha(n.base) + ".." + shortSha(n.landed)
		note := fmt.Sprintf("Told %d other live %s on %s about %s: %s.", len(told), plural(len(told), "run", "runs"), shown, at, strings.Join(told, ", "))
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			return e.event(ctx, tx, run{ID: n.runID, Account: n.account}, "land_notice", nil, nil, note)
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return len(told), shown, errors.Join(errs...)
}

// quietLandNotice says that a land r did not wait for goes only into r's history: r is paused, stalled, held or waiting
// on another live run, and even a message that keeps paused_at starts a turn. It reads the locked run, so it also
// catches one that moved since tellSiblings picked it to a step where this land, with renamed files or not, is no news.
func quietLandNotice(ctx context.Context, tx pgx.Tx, r run, renamed bool) (bool, error) {
	switch r.Status {
	case Stalled, ParkedSignoff, WaitingBudget, WaitingQuota, WaitingGateway:
		return true, nil
	case Running:
		if r.Step < 0 || r.Step >= len(r.Def.Steps) || onLandStep(r) || !renamed && !workStep(r.Def.Steps[r.Step]) {
			return true, nil
		}
		var quiet bool
		err := tx.QueryRow(ctx, `SELECT r.paused_at IS NOT NULL OR NOT `+notWaitingOnLiveRun+`
 OR EXISTS (SELECT 1 FROM workflow_model_waits WHERE run_id=r.id AND resolved_at IS NULL)
 FROM workflow_runs r WHERE r.id=$1`, r.ID).Scan(&quiet)
		return quiet, err
	}
	return false, nil // messageLocked buffers waiting and queued runs and rejects ended ones.
}

// openAskNotice ends the notice to a run waiting on an open ask at its land step.
const openAskNotice = "\n\nThis run was waiting on your open ask at its land step, and main moved under it: check whether your open ask is still needed. " +
	"Intelligence woke you with this notice, and the ask no longer shows to Zach. Fetch and read what landed. " +
	"If the landed commits resolve it, go on: carry on with the land step, verify the diff tests on the updated base and say in the run what resolved it. " +
	"If it is still needed, ask again (intelligence workflow ask), replacing it with what is still open after the landing."

// tellOpenAsk tells account's run runID, waiting on an open ask at its land step, of a sibling's
// land, and wakes it with the notice (resumeWaiting) so it can go on or ask again rather than
// wait on Zach for something the land may have resolved. A run that moved meanwhile gets the
// notice as any other run does, and so does one whose ask a land cannot resolve: an ask for a
// secret (waking would dismiss its fields while Zach may be filling them in), one that is Zach's
// alone to answer (ownerOnlyAsk) or one made ahead (--for-step), which stays open to Zach until he
// answers it. Their notice waits for his reply.
func (e *Engine) tellOpenAsk(ctx context.Context, tx pgx.Tx, account int64, runID, what, text string) error {
	if err := agenttext.Validate(what + "\n" + text); err != nil {
		return bad("%s", err)
	}
	r, err := e.lockQueueAndRun(ctx, tx, account, runID)
	if err != nil {
		return err
	}
	if r.Status != Waiting || r.Step < 0 || r.Step >= len(r.Def.Steps) || r.Def.Steps[r.Step].ID != LandStepID {
		return e.MessageTx(ctx, tx, account, runID, what, text)
	}
	ahead, err := openAheadAsk(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	var secrets bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending' AND NOT inferred)`, r.ID).Scan(&secrets); err != nil {
		return err
	}
	by, err := ownerOnlyAsk(ctx, tx, r)
	if err != nil {
		return err
	}
	if ahead.Open || secrets || by != "" {
		return e.MessageTx(ctx, tx, account, runID, what, text)
	}
	text += openAskNotice
	prompt := fmt.Sprintf("%s:\n\n%s\n\nDecide what it means for the run, then move it with intelligence workflow (next, back, skip, ask or fail) --run %s.", what, text, r.ID)
	return e.resumeWaiting(ctx, tx, r, prompt, "message", what, false)
}

func (e *Engine) tellSiblingsBestEffort(ctx context.Context, n landNotice) (int, string) {
	told, shown, err := e.tellSiblings(ctx, n)
	if err != nil && ctx.Err() == nil {
		log.Printf("workflow land notices (run %s): %v", n.runID, err)
	}
	return told, shown
}

// noticeText is what each other live run's orchestrator is told of n.
func noticeText(n landNotice, shown string) (what, text string) {
	what = "Another run landed on this repository's main"
	at := shortSha(n.base) + ".." + shortSha(n.landed)
	kind := "landed"
	if n.revert {
		kind = "landed a revert,"
	}
	changed := fmt.Sprintf("%d %s changed", n.files, plural(n.files, "file", "files"))
	if n.filesUnknown {
		changed = "the files it changed were not counted"
	}
	moved := "no files renamed or moved"
	if len(n.renamed) > 0 {
		moved = "renamed or moved: " + strings.Join(n.renamed[:min(len(n.renamed), maxNoticeRenames)], ", ")
		if len(n.renamed) > maxNoticeRenames {
			moved += fmt.Sprintf(" and %d more", len(n.renamed)-maxNoticeRenames)
		}
	}
	text = fmt.Sprintf("Run %s (“%s”) %s %s on %s: %s; %s.\n\n"+
		"If a builder of this run is working now, pass this on to it (paseo send --no-wait <its id> \"<this message>\"). "+
		"It fetches (git fetch origin) and reads what landed (git diff --stat %s %s), then carries on with targeted tests. "+
		"Rebase early (git rebase origin/main) only if building on the old tree would waste work. "+
		"When the run is next to land, test the diff on the newest main as the repository's AGENTS.md directs. If main advances after review, verify the integrated diff again before push or handoff. A sibling landing alone never calls for the full suite. "+
		"A run at a gate or later needs nothing now: the gates check the base before testing (intelligence workflow base-check).",
		n.runID, oneLine(n.title), kind, at, shown, changed, moved, n.base, n.landed)
	return what, text
}

// landed records the push r made to its base branch itself (a V1 run; a V2 run's land service
// tells the other runs itself). MoveRun tells the other live runs once it commits.
func (e *Engine) landed(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if m.By != "" || m.Nothing != "" {
		return e.answerLanding(ctx, tx, r, m)
	}
	l := m.Landed
	switch {
	case r.Runtime == RuntimeContainer:
		return "", bad("This is a V2 run: its land service tells the other runs on the repository when it lands. Land with intelligence workflow land.")
	case l == nil || !commitRe.MatchString(l.Base) || !commitRe.MatchString(l.Landed) || l.Base == l.Landed:
		return "", bad("landed needs the range it pushed: --range <base branch's commit before the push>..<the pushed commit>, run in the run's worktree.")
	case l.Files < 0 || len(l.Renamed) > 500:
		return "", bad("landed's report is not one the CLI makes: run intelligence workflow landed in the run's worktree.")
	case r.Repo == "":
		return "", conflict("This run has no repository: there is no other run on it to tell.")
	}
	if known, err := landingKnown(ctx, tx, r, l.Landed); err != nil || known != "" {
		l.known = true
		return known, err
	}
	if err := e.finishWorker(ctx, tx, r, *l); err != nil {
		return "", err
	}
	if err := e.settlePush(ctx, tx, r, *l, &l.Files, "pushed by the run from its worktree", ""); err != nil {
		return "", err
	}
	text := fmt.Sprintf("Pushed %s..%s to the base branch: %d %s changed", shortSha(l.Base), shortSha(l.Landed), l.Files, plural(l.Files, "file", "files"))
	if len(l.Renamed) > 0 {
		text += ", " + fmt.Sprint(len(l.Renamed)) + " renamed or moved"
	}
	if err := e.event(ctx, tx, r, "landed", ptr(r.Step), nil, text+"."); err != nil {
		return "", err
	}
	// A run with a sign-off pushes only what its land step checked (land_rule.go): say when it did not.
	needsLandCheck := slices.ContainsFunc(r.Def.Steps, func(s Step) bool { return s.Kind == KindSignoff })
	if !needsLandCheck {
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM signoff_changes WHERE run_id = $1)`, r.ID).Scan(&needsLandCheck); err != nil {
			return "", err
		}
	}
	if needsLandCheck {
		var checked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM land_checks WHERE run_id = $1 AND head = $2 AND outcome = 'land')`, r.ID, l.Landed).Scan(&checked); err != nil {
			return "", err
		}
		if !checked {
			warn := fmt.Sprintf("Pushed %s without a passing intelligence workflow land check.", l.Landed)
			if err := e.event(ctx, tx, r, "land_unchecked", ptr(r.Step), nil, warn); err != nil {
				return "", err
			}
			return "Recorded: " + text + ". Warning (land_unchecked): " + warn + liveCheckNext(r), nil
		}
	}
	return "Recorded: " + text + "." + liveCheckNext(r), nil
}

// reportText is the text a move's land report, base check, change and land check carry, which MoveRun validates.
func reportText(m Move) string {
	parts := []string{m.By, m.Nothing}
	if m.Tag != nil {
		parts = append(parts, m.Tag.text()...)
	}
	if m.Finish != nil {
		parts = append(parts, m.Finish.Error, m.Finish.BaseRef)
	}
	if m.Landed != nil {
		parts = append(parts, m.Landed.Base, m.Landed.Landed)
		parts = append(parts, m.Landed.Renamed...)
	}
	if m.Base != nil {
		parts = append(parts, m.Base.Head, m.Base.Base, m.Base.BaseRef, m.Base.Detail)
		parts = append(parts, m.Base.Conflicts...)
		parts = append(parts, m.Base.Renamed...)
	}
	if m.Change != nil {
		parts = append(parts, m.Change.Patch...)
	}
	if c := m.Check; c != nil {
		parts = append(parts, c.Conflict, c.Changed, c.Failed, c.Checks)
		parts = append(parts, slices.Concat(c.Shared, c.RiskMain, c.RiskRun)...)
	}
	return strings.Join(parts, "\n")
}

// noticeFromReport is the notice of r's reported push.
func noticeFromReport(r run, l LandReport) landNotice {
	title := r.TaskSummary
	if strings.TrimSpace(title) == "" {
		title = r.Title
	}
	return landNotice{account: r.Account, runID: r.ID, title: title, repo: r.Repo, host: r.Host, base: l.Base, landed: l.Landed,
		files: l.Files, renamed: l.Renamed}
}

// baseCheck records how r's branch stands against its base (the CLI read it in the worktree). At a
// gate that checks the base, a stale branch goes back to the build step at once, unless a later
// step rebases and the gate can review it as it is (rebaseLater).
func (e *Engine) baseCheck(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	c := m.Base
	if c == nil {
		return "", bad("base-check runs in the run's worktree, a git checkout with an origin: run intelligence workflow base-check there.")
	}
	if err := validBaseCheck(*c); err != nil {
		return "", err
	}
	if c.Stale {
		if at, ok := rebaseLater(r.Def, r.Step, *c); ok {
			if err := e.event(ctx, tx, r, "base_check", ptr(r.Step), nil, staleReviewedText(r.Def, at, *c)); err != nil {
				return "", err
			}
			return reviewAsIs(r.Def, at, *c), nil
		}
	}
	if err := e.event(ctx, tx, r, "base_check", ptr(r.Step), nil, baseCheckSummary(*c)); err != nil {
		return "", err
	}
	if !c.Stale {
		return fmt.Sprintf("Fresh enough: %s is %d %s behind %s, with no conflict and no renamed or moved path it changes. "+
			"Go on with the diff tests required by the repository's AGENTS.md.", shortSha(c.Head), c.Behind, plural(c.Behind, "commit", "commits"), c.BaseRef), nil
	}
	if baseCheckGate(r.Def, r.Step) {
		return e.sendBackStale(ctx, tx, r, *c)
	}
	return "Stale, but this step is not a gate that sends it back: " + strings.TrimSpace(c.Detail), nil
}

func validBaseCheck(c runner.BaseCheck) error {
	if !commitRe.MatchString(c.Head) || !commitRe.MatchString(c.Base) || c.Behind < 0 || (c.Stale && strings.TrimSpace(c.Detail) == "") {
		return bad("the base check is not one the CLI makes: run intelligence workflow base-check in the run's worktree.")
	}
	return nil
}

func baseCheckSummary(c runner.BaseCheck) string {
	if c.Stale {
		return "Stale: " + strings.TrimSpace(c.Detail)
	}
	return fmt.Sprintf("Fresh: %s is %d %s behind %s (%s).", shortSha(c.Head), c.Behind, plural(c.Behind, "commit", "commits"), c.BaseRef, shortSha(c.Base))
}

// sendBackStale sends r, at a gate that checks the base, back to its build step for a rebase, and
// tells its orchestrator when someone else (the gate's checker) found it.
func (e *Engine) sendBackStale(ctx context.Context, tx pgx.Tx, r run, c runner.BaseCheck) (string, error) {
	to := buildStep(r)
	detail := strings.TrimSpace(c.Detail)
	if to < 0 {
		return "", conflict("Not moved: the branch is stale, and this workflow has no build step to send it back to. %s", detail)
	}
	why := "Stale base, found before the gate's diff tests: " + detail
	msg, err := e.move(ctx, tx, r, Move{Move: "back", Step: r.Def.Steps[to].ID, Why: why})
	if err != nil {
		return "", err
	}
	if err := e.checkpointContainer(ctx, tx, r, "back"); err != nil {
		return "", err
	}
	head := fmt.Sprintf("Sent back to step %d (%s) for a rebase: %s", to+1, r.Def.Steps[to].Title, detail)
	if caller := callerAgentIDFrom(ctx); caller == "" || caller != r.Orchestrator {
		back := r
		back.Step = to
		if err := e.sendInput(ctx, tx, back, "message", "Sent back for a rebase", head+"\n\n"+msg, nil); err != nil {
			return "", err
		}
		return head + "\n\nIf you are the gate's checker: do not run the tests on this branch. Report this to the orchestrator, which has been told, and end your turn.", nil
	}
	return head + "\n\n" + msg, nil
}

// staleRefusal is what next or skip into a gate that checks the base gets on a stale branch.
func staleRefusal(d Definition, to int, c runner.BaseCheck) error {
	return conflict("Not moved: step %d (%s) checks the base before testing, and this branch is stale. %s "+
		"Then run this move again.", to+1, d.Steps[to].Title, strings.TrimSpace(c.Detail))
}
