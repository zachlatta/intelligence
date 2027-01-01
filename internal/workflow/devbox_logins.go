package workflow

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A burst devbox has none of the account's logins: no PDW, no vault agent, nothing the account's
// own computers were signed in to by hand. At most it reads PDW, through this server
// (internal/pdwtokens), which placement does not count on. So the system puts a run on one only when its workflow
// and repository are recorded as working without them (settings.DevboxWork), and never a scheduled
// one. The rule itself is the SQL function devbox_allows, which every placement path asks (through
// eligibleHosts, newRunHost and offDevbox here, and in internal/devbox's detector), so a run no one
// recorded stays on its own host. A person can still pick a box by name, once warned.

const devboxNoLogins = "%s is a burst devbox: it has no PDW or vault login, and no other login of this account's. A run that needs one cannot finish there."

// DevboxNoLogins is what a person is told before putting a run on burst devbox host.
func DevboxNoLogins(host string) string { return fmt.Sprintf(devboxNoLogins, host) }

// unwarned refuses host, a burst devbox, named without WithDevboxAccepted.
func unwarned(host string) error {
	return conflict(devboxNoLogins+" Only the account's owner can use it anyway, by confirming that they read this (acceptNoLogins).", host)
}

type devboxAcceptedKey struct{}

// WithDevboxAccepted marks ctx as a person's choice of a burst devbox by name, made after reading
// DevboxNoLogins.
func WithDevboxAccepted(ctx context.Context) context.Context {
	return context.WithValue(ctx, devboxAcceptedKey{}, true)
}

func devboxAccepted(ctx context.Context) bool {
	ok, _ := ctx.Value(devboxAcceptedKey{}).(bool)
	return ok
}

// scheduledStart says whether ctx is starting a schedule's run (withScheduledRun).
func scheduledStart(ctx context.Context) bool {
	return scheduledRunFrom(ctx).scheduleID != ""
}

// devboxWork is what the rule decides on: a workflow in the projects it works in, as run (""
// for a new run, or the run a new one retries).
type devboxWork struct {
	account    int64
	workflowID string
	run        string
	repos      []repoRef
	own        []string // the workflow's host, and the one the run is on: work's own even when a laptop
	scheduled  bool     // a schedule is starting it: its run does not say so yet
	unchosen   bool     // a queued run whose finder is still to choose its project: repos is only what its text names
}

// work is r in repos, the projects it needs (runPlacementRepos).
func (r run) work(repos []repoRef) devboxWork {
	return devboxWork{account: r.Account, workflowID: r.WorkflowID, run: r.ID, repos: repos, own: []string{r.Def.Host, r.Host},
		unchosen: r.Status == Queued && !r.ProjectSelected && r.RequestedRepo == "" && r.Def.normalized().Project.Mode == ProjectMatch}
}

// newWork is a new run of workflowID, whose host is home, in repos, started by ctx's caller.
func newWork(ctx context.Context, account int64, workflowID, home string, repos []repoRef) devboxWork {
	retryOf, _ := ctx.Value(retryOfKey{}).(string)
	return devboxWork{account: account, workflowID: workflowID, run: retryOf, repos: repos, own: []string{home}, scheduled: scheduledStart(ctx)}
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// IsDevbox says whether host is a burst devbox.
func IsDevbox(ctx context.Context, q rowQuerier, host string) (bool, error) {
	var box bool
	err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND ephemeral)", host).Scan(&box)
	return box, err
}

// devboxAllows says whether the system may put w on a burst devbox (devbox_allows). It never puts one
// there whose project is still to be chosen, as that may turn out to need any login, or whose saved work
// waits for a permanent host.
func devboxAllows(ctx context.Context, tx pgx.Tx, w devboxWork) (bool, error) {
	if w.scheduled || w.unchosen || len(w.repos) == 0 {
		return false, nil
	}
	if waits, err := savedWorkWaits(ctx, tx, w.run); err != nil || waits {
		return false, err
	}
	var ok bool
	err := tx.QueryRow(ctx, "SELECT devbox_allows($1, $2, NULLIF($3, '')::uuid, $4::text[])", w.account, w.workflowID, w.run, repoDirs(w.repos)).Scan(&ok)
	return ok, err
}

// withoutLaptops are hosts, in their order, less those that come and go (hosts.intermittent) and are
// not work's own. A laptop drops its work when its lid closes, so the system sends none there: only
// a person or agent who names it, or a workflow set to it, does. Every path that picks a host by
// itself asks this, through allowedHosts or resolveHomeHost.
func withoutLaptops(ctx context.Context, tx pgx.Tx, hosts, own []string) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT name FROM hosts WHERE name = ANY($1::text[]) AND intermittent", hosts)
	if err != nil {
		return nil, err
	}
	laptops, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return slices.Contains(laptops, h) && !slices.Contains(own, h) }), nil
}

// allowedHosts are hosts without the laptops that are not w's own, nor the burst devboxes unless w
// may go to one.
func allowedHosts(ctx context.Context, tx pgx.Tx, hosts []string, w devboxWork) ([]string, error) {
	hosts, err := withoutLaptops(ctx, tx, hosts, w.own)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, "SELECT name FROM hosts WHERE name = ANY($1::text[]) AND ephemeral", hosts)
	if err != nil {
		return nil, err
	}
	boxes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(boxes) == 0 {
		return hosts, err
	}
	if ok, err := devboxAllows(ctx, tx, w); err != nil || ok {
		return hosts, err
	}
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return slices.Contains(boxes, h) }), nil
}

// homeInstead is host, or when it is a burst devbox w may not use, the host of the account's to use
// instead ("" when it has none, and why).
func homeInstead(ctx context.Context, tx pgx.Tx, host string, d Definition, w devboxWork) (home, why string, _ error) {
	if box, err := IsDevbox(ctx, tx, host); err != nil || !box {
		return host, "", err
	}
	if ok, err := devboxAllows(ctx, tx, w); err != nil || ok {
		return host, "", err
	}
	return resolveHomeHost(ctx, tx, run{ID: w.run, Account: w.account, Host: host, Def: d}, w.repos)
}

// newRunHost is the host a new run of d starts on, given host, which its caller named (chosen), its
// workflow is set to, or host auto picked. Only a person who was told what a burst devbox lacks
// (WithDevboxAccepted) starts a run there by naming it, and accepted says so; a schedule never does.
// A workflow set to a box, or a run retried from one, uses it only for allowed work, and goes to a
// permanent host otherwise.
func (e *Engine) newRunHost(ctx context.Context, tx pgx.Tx, account int64, workflowID string, d Definition, host, chosen, input, explicitRepo string) (_ string, accepted bool, _ error) {
	box, err := IsDevbox(ctx, tx, host)
	if err != nil || !box {
		return host, false, err
	}
	retryOf, _ := ctx.Value(retryOfKey{}).(string)
	named := chosen == host && retryOf == ""
	switch {
	case scheduledStart(ctx) && named:
		return "", false, ScheduleOnDevbox(host)
	case devboxAccepted(ctx) && !scheduledStart(ctx):
		return host, true, nil
	case named:
		return "", false, unwarned(host)
	}
	required, optional, err := placementRepos(d, input, explicitRepo)
	if err != nil {
		required, optional = nil, "" // routes read from Git later: unknown, so not allowed
	}
	if optional != "" {
		if _, has, err := namedRepoOn(ctx, tx, account, host, d.Host, optional); err != nil {
			return "", false, err
		} else if has {
			required = []repoRef{{d.Host, optional}}
		}
	}
	home, why, err := homeInstead(ctx, tx, host, d, newWork(ctx, account, workflowID, d.Host, required))
	if err != nil {
		return "", false, err
	}
	if home == "" {
		return "", false, bad(devboxNoLogins+" This run may need a login, and %s.", host, why)
	}
	if home != host && d.Project.TreeSource != nil {
		return "", false, bad(devboxNoLogins+" Set this workflow to a permanent host.", host)
	}
	return home, false, nil
}

// markDevboxStart records on new run id what the rule needs to remember: that a schedule started it,
// or that a person put it on its burst devbox.
func (e *Engine) markDevboxStart(ctx context.Context, tx pgx.Tx, id string, onDevbox bool) error {
	if !onDevbox && !scheduledStart(ctx) {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET burst_barred = CASE WHEN $2 THEN 'scheduled' ELSE burst_barred END,
		burst_accepted_at = CASE WHEN $3 THEN $4::timestamptz END WHERE id = $1`, id, scheduledStart(ctx), onDevbox, e.Now())
	return err
}

// ScheduleOnDevbox refuses a schedule set to burst devbox host.
func ScheduleOnDevbox(host string) error {
	return bad("a schedule cannot use %s: it is a burst devbox, with no PDW or vault login, and it goes away. Leave the host out, or name a permanent one", host)
}

// offDevbox takes run r, on a burst devbox and not started, off it when it may not be there: not
// chosen by a person and not allowed (it was moved before the rule, or its record was removed). It
// goes back to its own host's queue, in the place its age gives it. left says it moved; hold is why
// it must not start yet when it could not. The caller holds r.Host's queue lock and r's row lock (or
// will not start r without it); the other host's lock is only tried, as lock order is by name.
func (e *Engine) offDevbox(ctx context.Context, tx pgx.Tx, r run) (left bool, hold string, _ error) {
	started := !r.nothingRan() || r.ResumeQueuedAt != nil || r.Status != WaitingDependency && r.Status != Queued && r.StartRetryAt == nil
	if started || r.Runtime == RuntimeContainer {
		return false, "", nil
	}
	if box, err := IsDevbox(ctx, tx, r.Host); err != nil || !box {
		return false, "", err
	}
	var accepted bool
	if err := tx.QueryRow(ctx, "SELECT burst_accepted_at IS NOT NULL FROM workflow_runs WHERE id = $1 FOR UPDATE", r.ID).Scan(&accepted); err != nil || accepted {
		return false, "", err
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return false, "", err
	}
	if ok, err := devboxAllows(ctx, tx, r.work(repos)); err != nil || ok {
		return false, "", err
	}
	need := r.repoRefs()
	if len(repos) > 0 && r.Repo == "" {
		need = append(need, repos[0])
	}
	home, why, err := resolveHomeHost(ctx, tx, r, need)
	if err != nil {
		return false, "", err
	}
	if home == "" {
		return false, fmt.Sprintf("%s has no PDW or vault login, which this run may need, and %s", r.Host, why), nil
	}
	locked, err := tryLockQueue(ctx, tx, home)
	if err != nil {
		return false, "", err
	}
	if !locked {
		return false, fmt.Sprintf("going back to %s: %s has no PDW or vault login, which this run may need", home, r.Host), nil
	}
	if r.WorkspaceID != "" {
		// A failed start made it; no agent ever ran in it.
		if err := e.archiveRun(ctx, tx, r); err != nil {
			return false, "", err
		}
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET workspace_id = '' WHERE id = $1", r.ID); err != nil {
			return false, "", err
		}
	}
	reason := fmt.Sprintf("%s is a burst devbox with no PDW or vault login, and this run is not known to work without one", r.Host)
	if err := e.moveRunHost(ctx, tx, r, home, "home", reason); err != nil {
		return false, "", err
	}
	if r.StartRetryAt != nil {
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_at = $2, start_retry_queued = false, reconnect_wait_due_at = NULL
			WHERE id = $1`, r.ID, e.Now()); err != nil {
			return false, "", err
		}
	}
	return true, "", nil
}

// credentialMove says whether m says a login is missing: a fail whose --blocked-by says so, or any
// ask the ask path would give a password field or record as a credential ask, on a sign-off step too.
// So none of those waits on a box. A login asked for in other words is askOnDevbox's.
func credentialMove(m Move) bool {
	switch m.Move {
	case "fail":
		return strings.EqualFold(strings.TrimSpace(m.BlockedBy), "credential")
	case "ask":
		return len(m.Secrets) > 0 || AskNeedsCredentialSlot(m.BlockedBy, m.Note)
	}
	return false
}

// loginWordsRe is what makes a sign-off's ask on a burst devbox say whether it is about a login. A
// needless match costs its agent one more command, so it is broad.
var loginWordsRe = regexp.MustCompile(`(?i)\b(?:log(?:ged|ging)?[ -]?(?:in|on|into)|logins?|sign(?:ed|ing)?[ -]?(?:in|into)|(?:re-?)?auth(?:enticat\w*|oriz\w*)?|` +
	`unauth\w*|40[13]|pdw|\w*vault\w*|credentials?|pass(?:word|phrase|code)s?|tokens?|secrets?|api[ -]?keys?|2fa|mfa|otp)\b`)

// askOnDevbox refuses an ask on r that names nothing with --blocked-by while r is on a burst devbox
// and has a host to go home to: before a person is asked, its agent says whether a login is what is
// missing, which would send r home, rather than the server guessing from the note. A sign-off is a
// question of its own, so it is asked as it is unless its note mentions logins at all. On a
// preApproved run an ordinary decision stays the agent's own (preApprovalRefusal).
func askOnDevbox(ctx context.Context, tx pgx.Tx, r run, note string, preApproved bool) error {
	if r.Runtime == RuntimeContainer {
		return nil
	}
	signoff := r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff
	if signoff && !loginWordsRe.MatchString(note) {
		return nil
	}
	if box, err := IsDevbox(ctx, tx, r.Host); err != nil || !box {
		return err
	}
	if home, _, err := resolveHomeHost(ctx, tx, r, r.repoRefs()); err != nil || home == "" {
		return err
	}
	const login = "This run is on a burst devbox, which has no vault or other login and at most reads PDW, and nobody is asked for one here. " +
		"If a login, password, token or access is missing in any way, ask again with --blocked-by credential: the run then goes back to its own computer, which may have it, and carries on there."
	if preApproved {
		return bad("%s\n\n%s", preApprovalRefusal(), login)
	}
	return bad("Not asked. "+login+" "+
		"If this is about anything else, a decision or a sign-off, ask again with what it is: --blocked-by %s (other with --why '<one line>').", otherReasons())
}

// otherReasons are BlockedByReasons without credential.
func otherReasons() string {
	return strings.Join(slices.DeleteFunc(slices.Clone(BlockedByReasons), func(s string) bool { return s == "credential" }), "|")
}
