package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Finishing (README, Workflows, Finishing). A run does not end as succeeded (done, next or skip at its
// last step, a steer, an automatic sign-off) while it has commits of its own its base branch lacks,
// unless it named another run that landed them or said why nothing was to land; and a run whose code
// landed says how its live check went, unless it only pushed straight to the base branch in a workflow
// with no land step (live_checks.go). The evidence is Git's and the landing
// records, never what the run writes: the CLI reads a V1 run's workspace (repoFinish), the host a V2
// run's checkout (delivery.go).
//
// A refusal changes nothing. Failing and canceling are not held to this, nor is a run with no
// repository, nor one started before the rule (workflow_runs.finish_rule). A move that brings no
// evidence is refused, whatever sent it.

// FinishReport is what a finishing move's CLI read of a V1 run's own commits. Error says why it could
// not; NoCode, that the workspace holds no repository, or one with no work in it.
type FinishReport struct {
	runner.Unlanded
	NoCode bool   `json:"noCode,omitempty"`
	Error  string `json:"error,omitempty"`
}

// problem is why f says nothing of the run's commits, "" when it does.
func (f *FinishReport) problem() string {
	bad := func(shas []string) bool {
		return slices.ContainsFunc(shas, func(c string) bool { return !commitRe.MatchString(c) })
	}
	switch {
	case f == nil:
		return "the intelligence CLI that asked did not say; it may be older than this rule, and hosts update themselves after a server deploy"
	case f.Error != "":
		return strings.TrimSpace(f.Error)
	case f.NoCode && f.Count == 0 && len(f.Landed) == 0:
		return ""
	case !commitRe.MatchString(f.Head) || f.BaseRef == "" || f.Count < 0 || (f.Count > 0) != (len(f.Commits) > 0) || bad(f.Commits) || bad(f.Landed):
		return "the report is not one the intelligence CLI makes"
	}
	return ""
}

// Landing answers (workflow_run_landing_answers.kind).
const (
	landedByRun   = "landed_by"
	nothingToLand = "nothing"
)

type landingAnswer struct {
	kind    string
	commits []string
	unread  bool // given while the checkout could not be read: it holds only while that is so
}

// covers says the answer was given for each of commits.
func (a *landingAnswer) covers(commits []string) bool {
	return a != nil && !slices.ContainsFunc(commits, func(c string) bool { return !slices.Contains(a.commits, c) })
}

func landingAnswerOf(ctx context.Context, tx pgx.Tx, runID string) (*landingAnswer, error) {
	var a landingAnswer
	err := tx.QueryRow(ctx, `SELECT kind, commits, unread FROM workflow_run_landing_answers WHERE run_id = $1`, runID).Scan(&a.kind, &a.commits, &a.unread)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// otherWays ends a refusal over commits that did not land, after how to land them.
func otherWays(r run) string {
	return fmt.Sprintf(" If another run landed them, name it: intelligence workflow landed --run %s --by <run id> (its landing must be recorded). "+
		"If nothing was to land, say why: intelligence workflow landed --run %s --nothing '<why>'.", r.ID, r.ID)
}

// requireFinish refuses a move that would end r as succeeded with its code or its live check
// unaccounted for.
func (e *Engine) requireFinish(ctx context.Context, tx pgx.Tx, r run, m Move, finishing bool) error {
	if !finishing || r.Repo == "" {
		return nil
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT finish_rule FROM workflow_runs WHERE id = $1`, r.ID).Scan(&held); err != nil || !held {
		return err
	}
	answer, err := landingAnswerOf(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	f, ways := m.Finish, otherWays(r)
	if r.Runtime == RuntimeContainer {
		if f, err = containerFinish(ctx, tx, r); err != nil {
			return err
		}
	}
	if m.Move == "steer" && m.Into != "" {
		ways += fmt.Sprintf(" Run %s taking them over is such a reason.", m.Into)
	}
	if why := f.problem(); why != "" {
		if answer != nil && answer.unread {
			return requireLiveCheck(ctx, tx, r, FinishReport{}, answer)
		}
		return refuseDelivery(fmt.Sprintf("Not finished: Intelligence could not read whether this run's commits are on the base branch (%s). "+
			"The run stays at step %d. Try again in a few minutes.%s", why, r.Step+1, ways))
	}
	if f.Count > 0 && !answer.covers(f.Commits) {
		land := "land them the way this run's instructions say, then report the push: intelligence workflow landed --run " + r.ID + " --range <base>..<pushed>"
		if r.Runtime == RuntimeContainer {
			land = "this workflow has no land step, so another run has to land them"
			if r.Def.Index(LandStepID) >= 0 {
				land = "carry on to the land step and land them there: intelligence workflow land --run " + r.ID
			}
		}
		return refuseDelivery(fmt.Sprintf("Not finished: this run has %s not on %s (%s). The run stays at step %d. Do one of three things, "+
			"then finish again. To deliver them, %s.%s", aheadText(f.Count), f.BaseRef, shortShas(f.Commits), r.Step+1, land, ways))
	}
	return requireLiveCheck(ctx, tx, r, *f, answer)
}

// containerFinish is what the host read of a V2 run's checkout as it made the move, or the checkpoint
// an automatic move was decided on. A HEAD the land service landed is not missing (requireDelivery).
func containerFinish(ctx context.Context, tx pgx.Tx, r run) (*FinishReport, error) {
	rep := runnerReportFrom(ctx)
	if rep.Head == "" {
		rep = checkpointDeliveryFrom(ctx)
	}
	if rep.Head == "" || !rep.HasDelivery {
		return &FinishReport{Error: "the host did not report the run's checkout"}, nil
	}
	f := &FinishReport{Unlanded: runner.Unlanded{BaseRef: "the base branch", Head: rep.Head}}
	if rep.Landed != "" {
		f.Landed = []string{rep.Landed}
	}
	if rep.Ahead > 0 {
		delivered, err := landDelivered(ctx, tx, r.ID, rep.Head)
		if err != nil {
			return nil, err
		}
		if !delivered {
			f.Count, f.Commits = rep.Ahead, []string{rep.Head}
		}
	}
	return f, nil
}

func shortShas(shas []string) string {
	const most = 5
	var s []string
	for _, c := range shas[:min(len(shas), most)] {
		s = append(s, shortSha(c))
	}
	if len(shas) > most {
		s = append(s, "…")
	}
	return strings.Join(s, ", ")
}

// answerLanding records what r says of its commits that its base branch lacks: the run that landed
// them (m.By) or why nothing was to land (m.Nothing).
func (e *Engine) answerLanding(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	by, why := strings.TrimSpace(m.By), strings.TrimSpace(m.Nothing)
	switch {
	case m.Landed != nil || (by != "") == (why != ""):
		return "", bad("landed takes one of: --range <base>..<pushed>, --by <run id>, --nothing '<why>'.")
	case len(why) > 2000:
		return "", bad("the reason must fit in 2000 bytes")
	case r.Repo == "":
		return "", conflict("This run has no repository: it has nothing to land.")
	}
	var commits []string
	var newest int64 // when the last of them was committed
	unread := false
	if r.Runtime == RuntimeContainer {
		rep := runnerReportFrom(ctx)
		if rep.Head == "" || rep.Committed <= 0 {
			return "", conflict("Not recorded: the host could not read this run's checkout just now. Try again in a minute.")
		}
		commits, newest = []string{rep.Head}, rep.Committed
	} else if m.Finish == nil {
		return "", conflict("Not recorded: %s.", m.Finish.problem())
	} else if unread = m.Finish.problem() != ""; !unread {
		commits, newest = m.Finish.Commits, m.Finish.Newest
	}
	kind, event, text := nothingToLand, "nothing_to_land", "Nothing was to land: "+why
	var landedAt *time.Time
	if by != "" {
		at, err := checkLandedBy(ctx, tx, r, by, newest)
		if err != nil {
			return "", err
		}
		landedAt = &at
		kind, event, text = landedByRun, "landed_by", "Landed by run "+by+"."
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_landing_answers (run_id, account_id, kind, landed_by, reason, commits, at, unread, landed_at)
		VALUES ($1, $2, $3, nullif($4, '')::uuid, $5, $6, $7, $8, $9)
		ON CONFLICT (run_id) DO UPDATE SET kind = excluded.kind, landed_by = excluded.landed_by, reason = excluded.reason,
			commits = excluded.commits, at = excluded.at, unread = excluded.unread,
			landed_at = coalesce(excluded.landed_at, workflow_run_landing_answers.landed_at)`, r.ID, r.Account, kind, by, why, append([]string{}, commits...), e.Now(), unread, landedAt); err != nil {
		return "", err
	}
	if err := e.event(ctx, tx, r, event, ptr(r.Step), nil, text); err != nil {
		return "", err
	}
	if kind == landedByRun {
		return "Recorded: " + text + liveCheckNext(r), nil
	}
	return "Recorded: " + text, nil
}

// checkLandedBy is when run by landed r's commits, the last of them committed at newest (a Unix time).
// It refuses r itself, a run on another repository, and one with no push recorded since both r and
// that commit were there: an earlier landing has none of a later edit.
func checkLandedBy(ctx context.Context, tx pgx.Tx, r run, by string, newest int64) (time.Time, error) {
	var at time.Time
	if by = strings.ToLower(by); !uuidRe.MatchString(by) {
		return at, bad("--by takes the whole id of the run that landed them")
	}
	if by == strings.ToLower(r.ID) {
		return at, conflict("Not recorded: this run cannot name itself. Report its own push with intelligence workflow landed --range, or name the other run that landed its commits.")
	}
	type place struct{ repo, host, origin string }
	var mine, theirs place
	var landed *time.Time
	const where = `coalesce((SELECT max(h.origin_url) FROM host_repositories h WHERE h.host = r.host AND h.directory = r.repo), '')`
	if err := tx.QueryRow(ctx, `SELECT r.repo, r.host, `+where+` FROM workflow_runs r WHERE r.id = $1`, r.ID).Scan(&mine.repo, &mine.host, &mine.origin); err != nil {
		return at, err
	}
	err := tx.QueryRow(ctx, `SELECT r.repo, r.host, `+where+`, (SELECT max(l.at) FROM (
			SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'landed'
			UNION ALL SELECT q.finished_at FROM repo_land_requests q
			WHERE q.run_id = r.id AND q.kind = 'land' AND q.status = 'landed' AND q.pushed IS DISTINCT FROM false) l
			WHERE l.at >= greatest(me.created_at, to_timestamp($4::bigint + 1))) -- Git keeps whole seconds: one in the same second may be the later
		FROM workflow_runs r, workflow_runs me WHERE r.id = $1 AND r.account_id = $2 AND me.id = $3`, by, r.Account, r.ID, newest).
		Scan(&theirs.repo, &theirs.host, &theirs.origin, &landed)
	if errors.Is(err, pgx.ErrNoRows) {
		return at, bad("no run %s in this account", by)
	}
	if err != nil {
		return at, err
	}
	a, _ := repoIdentity(mine.repo, mine.host, mine.origin)
	b, shown := repoIdentity(theirs.repo, theirs.host, theirs.origin)
	if a != b {
		return at, conflict("Not recorded: run %s works on another repository (%s).", by, shown)
	}
	if landed == nil {
		return at, conflict("Not recorded: run %s has no landing recorded since this run's last commit. The run that pushed reports it with "+
			"intelligence workflow landed --range; if none did, say why nothing was to land.", by)
	}
	return *landed, nil
}

// The CLI's side: what it reads in a V1 run's workspace.

// repoFinish reads the run's own commits against its base branch: for a move that ends it (ifLast:
// only at its last step), its answer about them, and its live check. nil when there is nothing to
// say: the move does not end the run, or it is a V2 run, whose checkout the host reads.
func repoFinish(ctx context.Context, run string, ifLast bool, getenv func(string) string, client *http.Client) *FinishReport {
	if agentSock(getenv) != "" || !uuidRe.MatchString(run) {
		return nil
	}
	fail := func(what string, err any) *FinishReport {
		return &FinishReport{Error: strings.TrimSpace(fmt.Sprintf("%s: %v", what, err))}
	}
	var out, errb strings.Builder
	if SQLCLI(ctx, "sql", []string{"--json", `SELECT json_build_object('created', r.created_at, 'branch', r.branch, 'repo', r.repo,
		'directory', coalesce(w.directory, ''), 'last', r.step >= jsonb_array_length(v.definition->'steps') - 1)::text
		FROM workflow_runs r JOIN workflow_versions v USING (workflow_id, version)
		LEFT JOIN recorded_workspaces w ON w.host = r.host AND w.id = r.workspace_id WHERE r.id = '` + run + `'`},
		getenv, strings.NewReader(""), &out, &errb, client) != 0 {
		return fail("reading the run", errb.String())
	}
	var res sqlAnswer
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
		return fail("reading the run", err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil // the server says there is no such run
	}
	var at struct {
		Created                 time.Time
		Branch, Repo, Directory string
		Last                    bool
	}
	row, _ := res.Rows[0][0].(string)
	if err := json.Unmarshal([]byte(row), &at); err != nil {
		return fail("reading the run", err)
	}
	if ifLast && !at.Last || at.Repo == "" {
		return nil
	}
	top, found, err := workspaceTop(ctx, at.Directory, at.Repo, at.Branch, getenv("PWD"))
	if err != nil {
		return fail("reading the run's workspace", err)
	}
	if !found {
		return &FinishReport{NoCode: true}
	}
	u, err := runner.ReadUnlanded(ctx, os.Environ(), top, at.Branch, fetchOrigin(ctx, top), at.Created)
	if err != nil {
		return fail("reading the run's commits", err)
	}
	return &FinishReport{Unlanded: u, NoCode: u.Head == ""}
}

// workspaceTop is the checkout a run works in: its workspace's, or for one the host has not reported,
// the checkout of its branch at pwd. found is false when neither the workspace nor the run's
// repository is a Git checkout. A workspace that is gone, or no longer the checkout it was, is an
// error: it says nothing of the commits it had.
func workspaceTop(ctx context.Context, dir, repo, branch, pwd string) (top string, found bool, err error) {
	if dir == "" {
		if top, found, err = checkoutTop(ctx, pwd); err != nil || !found ||
			exec.CommandContext(ctx, "git", "-C", top, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run() != nil {
			return "", false, errors.New("the host has not reported it yet, and this directory is not a checkout of the run's branch")
		}
		return top, true, nil
	}
	if top, found, err = checkoutTop(ctx, dir); err != nil || found {
		return top, found, err
	}
	if _, repoFound, err := checkoutTop(ctx, repo); err != nil || repoFound {
		return "", false, errors.New("its directory is no longer a Git checkout")
	}
	return "", false, nil
}

// checkoutTop is the top of the checkout dir is in; found is false when dir is there and in none.
func checkoutTop(ctx context.Context, dir string) (top string, found bool, err error) {
	if _, err := os.ReadDir(dir); err != nil {
		return "", false, errors.New("its directory cannot be read")
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var errb strings.Builder
	cmd.Stderr = &errb
	out, err := cmd.Output()
	switch {
	case err == nil:
		return strings.TrimSpace(string(out)), true, nil
	case strings.Contains(errb.String(), "not a git repository (or any"):
		return "", false, nil
	}
	return "", false, fmt.Errorf("git: %s", strings.TrimSpace(errb.String()))
}

// fetchOrigin updates origin's default branch in top and returns its name, as the checkout or else
// origin has it (main when neither says). A fetch that fails leaves the last one: what follows reads what it can.
func fetchOrigin(ctx context.Context, top string) string {
	branch := "main"
	fctx, cancel := context.WithTimeout(ctx, baseFetchTimeout)
	defer cancel()
	if ref, err := exec.CommandContext(ctx, "git", "-C", top, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD").Output(); err == nil {
		if b := strings.TrimPrefix(strings.TrimSpace(string(ref)), "refs/remotes/origin/"); runner.ValidBranch(b) {
			branch = b
		}
	} else if out, err := exec.CommandContext(fctx, "git", "-C", top, "ls-remote", "--symref", "origin", "HEAD").Output(); err == nil {
		ref, _, _ := strings.Cut(string(out), "\t")
		if b, ok := strings.CutPrefix(ref, "ref: refs/heads/"); ok && runner.ValidBranch(b) {
			branch = b
		}
	}
	_ = exec.CommandContext(fctx, "git", "-C", top, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/heads/"+branch+":refs/remotes/origin/"+branch).Run()
	return branch
}
