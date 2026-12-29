package workflow

// Release tags (README, Workflows, Release tags): publishing one annotated gateway tag at a commit that
// already landed. It shares the sign-off step and the land step with a branch land and nothing else. An
// ask that names a tag has its own row (release_tag_requests), which only an approval of that very ask
// approves, and which one dispatch uses up. The ask records no commit to land, so its approval lands no
// branch, and a branch's approval has no row here, so it publishes no tag.
//
// The host reads Git, CI and the live server (internal/cli/land_tag_cli.go), as it does for a branch land. The server
// checks what it knows itself: the run's repository, the checked landing and the version it runs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// ReleaseTagRepo is the one repository whose gateway tags are published: the server's own, since the live
// commit compared is the server's.
const ReleaseTagRepo = "github.com/zachlatta/intelligence"

// The phases of a land move that carries a tag.
const (
	TagPhaseDispatch = "dispatch" // use the approval up, and allow the one push
	TagPhaseOutcome  = "outcome"  // what the remote has after it
)

// The states of an approval before its push has a result (release_tag_requests.state); the results are
// runner's.
const (
	TagStateRequested  = "requested"
	TagStateApproved   = "approved"
	TagStateDispatched = "dispatched"
)

// ReleaseTag is what a move says of a release tag. An ask at a sign-off step has the first part, which the
// approval is bound to. A land has it again, as the host reads it now, with its proof or its result.
type ReleaseTag struct {
	Name   string `json:"name"`
	Repo   string `json:"repo"`
	Target string `json:"target"` // the landed commit
	Main   string `json:"main"`   // origin's main that was reviewed
	Live   string `json:"live"`   // the commit the healthy server ran
	// Intervening is every commit of Main that Target does not have.
	Intervening []string `json:"intervening,omitempty"`

	Phase  string   `json:"phase,omitempty"`
	Object string   `json:"object,omitempty"` // the annotated tag object
	CISha  string   `json:"ciSha,omitempty"`
	CI     []string `json:"ci,omitempty"`     // the checks that passed on CISha
	DryRun string   `json:"dryRun,omitempty"` // the one ref the dry run named

	Outcome      string `json:"outcome,omitempty"`
	RemoteObject string `json:"remoteObject,omitempty"`
	RemoteTarget string `json:"remoteTarget,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// maxIntervening bounds the commits one approval accounts for: nobody reviews more by their ids.
const maxIntervening = 200

func (v ReleaseTag) Valid() error {
	switch {
	case !runner.ValidGatewayTag(v.Name):
		return bad("%q is not a gateway release tag: want gateway-v<N>, with no ref path and no refspec.", truncate(v.Name, 100))
	case !runner.FullCommitID(v.Target) || !runner.FullCommitID(v.Main) || !runner.FullCommitID(v.Live):
		return bad("a release tag needs the whole 40-digit ids of the landed commit, the reviewed main and the reviewed live commit.")
	case len(v.Intervening) > maxIntervening:
		return bad("%d commits came after the landed commit; one approval accounts for at most %d.", len(v.Intervening), maxIntervening)
	}
	seen := map[string]bool{v.Target: true}
	for _, sha := range v.Intervening {
		if !runner.FullCommitID(sha) || seen[sha] {
			return bad("each intervening commit is named once, by its whole id, and is not the landed commit.")
		}
		seen[sha] = true
	}
	if !seen[v.Main] || !seen[v.Live] {
		return bad("main and live are each the landed commit or one of the intervening commits: account for every commit after it.")
	}
	return nil
}

func SameCommits(a, b []string) bool {
	a, b = slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(a, b)
}

func (v ReleaseTag) text() []string {
	return append([]string{v.Name, v.Repo, v.Target, v.Main, v.Live, v.Phase, v.Object, v.CISha, v.DryRun, v.Outcome, v.RemoteObject, v.RemoteTarget, v.Detail},
		slices.Concat(v.Intervening, v.CI)...)
}

type tagRow struct {
	id                                           int64
	repo, tag, target, main, live, state, object string
	intervening                                  []string
}

// latestTagRow is r's newest request for tag name ("" for any), locked, or nil.
func latestTagRow(ctx context.Context, tx pgx.Tx, runID, name string) (*tagRow, error) {
	var t tagRow
	err := tx.QueryRow(ctx, `SELECT id, repo, tag, target_sha, reviewed_main, reviewed_live, state, tag_object, intervening
		FROM release_tag_requests WHERE run_id = $1 AND ($2 = '' OR tag = $2) ORDER BY id DESC LIMIT 1 FOR UPDATE`, runID, name).
		Scan(&t.id, &t.repo, &t.tag, &t.target, &t.main, &t.live, &t.state, &t.object, &t.intervening)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// tagRunRepo is r's canonical repository, "" unless it is the one whose tags are published.
func (e *Engine) tagRunRepo(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	var origin string
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(origin_url), '') FROM host_repositories WHERE host = $1 AND directory = $2`, r.Host, r.Repo).Scan(&origin); err != nil {
		return "", err
	}
	if repo, _ := repoIdentity(r.Repo, r.Host, origin); repo == ReleaseTagRepo {
		return repo, nil
	}
	return "", nil
}

// checkedLanding is the run whose recorded landing put sha on repo's base branch after its checks passed: a
// land service's or merge queue's push that the remote confirmed, or a V1 run's own. However else it landed, a
// commit is refused when a push of it was recorded with no passing land check, or when its deployment did not
// pass its checks: the service keeps that beside the landing, and the queue fails the request itself.
func checkedLanding(ctx context.Context, tx pgx.Tx, account int64, repo, sha string) (string, error) {
	// A land_unchecked event is written beside its landed one, which is the one with an index.
	var unchecked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_events l
			JOIN workflow_run_events u ON u.run_id = l.run_id AND u.kind = 'land_unchecked' AND strpos(u.text, $2::text) > 0
		WHERE l.kind = 'landed' AND l.account_id = $1)`, account, sha).Scan(&unchecked); err != nil {
		return "", err
	}
	if unchecked {
		return "", conflict("%s was pushed without a passing land check (land_unchecked): it gets no release tag.", sha)
	}
	var deploy string
	err := tx.QueryRow(ctx, `SELECT status FROM (
			SELECT status FROM repo_deploy_verifications WHERE account_id = $1 AND repo = $2 AND sha = $3 AND status <> 'verified'
			UNION ALL SELECT status FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND landed_sha = $3 AND status = 'failed') d
		LIMIT 1`, account, repo, sha).Scan(&deploy)
	if err == nil {
		return "", conflict("The deployment of %s has not passed its checks (%s): it gets no release tag.", sha, strings.ReplaceAll(deploy, "_", " "))
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var runID string
	// pushed is NULL when nobody knows whether the push arrived: that is no landing.
	err = tx.QueryRow(ctx, `SELECT run_id::text FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND landed_sha = $3
		AND kind = 'land' AND status = 'landed' AND pushed IS TRUE
		AND NOT (direct_why <> '' AND EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = run_id AND r.runtime = 'paseo')) -- a V1 run's own push, below
		ORDER BY id DESC LIMIT 1`, account, repo, sha).Scan(&runID)
	if err == nil {
		return runID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// A V1 run's own push: the check that allowed that very commit, then the report of it.
	rows, err := tx.Query(ctx, `SELECT r.id::text, r.repo, r.host,
			coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = r.host AND o.directory = r.repo), '')
		FROM land_checks k JOIN workflow_runs r ON r.id = k.run_id
		WHERE k.account_id = $1 AND k.head = $2 AND k.outcome = 'land' AND coalesce((k.detail->>'tested')::boolean, false)
		  AND EXISTS (SELECT 1 FROM workflow_run_events l WHERE l.run_id = k.run_id AND l.kind = 'landed' AND l.at >= k.created_at
			AND strpos(l.text, '..' || $3::text || ' to the base branch') > 0)
		ORDER BY k.id DESC`, account, sha, shortSha(sha))
	if err != nil {
		return "", err
	}
	type landing struct{ ID, Repo, Host, Origin string }
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[landing])
	if err != nil {
		return "", err
	}
	for _, l := range found {
		if at, _ := repoIdentity(l.Repo, l.Host, l.Origin); at == repo {
			return l.ID, nil
		}
	}
	return "", conflict("No checked landing of %s on %s is recorded, so it gets no release tag.", sha, repo)
}

// tagStands is what both the ask and the dispatch need of v, of what the server knows itself.
func (e *Engine) tagStands(ctx context.Context, tx pgx.Tx, r run, v ReleaseTag) (landingRun string, err error) {
	if err := v.Valid(); err != nil {
		return "", err
	}
	if r.Runtime == RuntimeContainer {
		return "", conflict("A release tag is published from a V1 run's worktree: a container run has no way to push one.")
	}
	repo, err := e.tagRunRepo(ctx, tx, r)
	if err != nil {
		return "", err
	}
	if repo == "" || v.Repo != repo {
		return "", conflict("Release tags are published to %s alone, by a run on it. An approval of another repository does not count here.", ReleaseTagRepo)
	}
	if e.Version != v.Live {
		return "", conflict("The live server does not run the reviewed commit %s: review the release again.", v.Live)
	}
	return checkedLanding(ctx, tx, r.Account, repo, v.Target)
}

// checkTagAsk refuses an ask that names a tag before anything of it is written, and gives the text that
// its approver is shown: the server's own words, whatever the note says.
func (e *Engine) checkTagAsk(ctx context.Context, tx pgx.Tx, r run, m Move) (landingRun, shown string, err error) {
	v := m.Tag
	if v == nil {
		return "", "", nil
	}
	switch {
	case !onSignoffStep(r):
		return "", "", conflict("A release tag is asked for at a sign-off step; this run is at step %d.", r.Step+1)
	case m.ForStep != "" || m.Solo != "" || len(m.Secrets) > 0 || m.Change != nil || v.Phase != "":
		return "", "", bad("an ask for a release tag asks for that alone: no change to land, --for-step, --solo or --secret.")
	}
	if landingRun, err = e.tagStands(ctx, tx, r, *v); err != nil {
		return "", "", err
	}
	if err := tagNameFree(ctx, tx, r.Account, *v); err != nil {
		return "", "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n---\n\n**Approving this publishes one release tag, and lands no branch.**\n\n"+
		"- Tag: `%s` (new, annotated, never moved)\n- Repository: `%s`\n- Commit: `%s`, landed by run %s\n- Reviewed main: `%s`\n- Reviewed live: `%s`\n",
		v.Name, v.Repo, v.Target, landingRun, v.Main, v.Live)
	if len(v.Intervening) == 0 {
		b.WriteString("- Commits on main after it: none\n")
	} else {
		fmt.Fprintf(&b, "- Commits on main after it, not in the tag (%d):\n", len(v.Intervening))
		for _, sha := range v.Intervening {
			fmt.Fprintf(&b, "  - `%s`\n", sha)
		}
	}
	fmt.Fprintf(&b, "\nThe approval is good for one push. An approval given without this ask on screen names the tag in its text: \"Publish %s\".", v.Name)
	return landingRun, b.String(), nil
}

func (e *Engine) recordTagAsk(ctx context.Context, tx pgx.Tx, r run, ask int64, v *ReleaseTag, landingRun string) error {
	if v == nil {
		return nil
	}
	between := v.Intervening
	if between == nil {
		between = []string{}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO release_tag_requests (account_id, run_id, step, ask_event_id, repo, tag, target_sha, reviewed_main, reviewed_live, intervening, landing_run_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		r.Account, r.ID, r.Step, ask, v.Repo, v.Name, v.Target, v.Main, v.Live, between, landingRun, e.Now()); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "tag_requested", ptr(r.Step), nil, fmt.Sprintf("Asked to publish %s at %s on %s.", v.Name, v.Target, v.Repo))
}

// tagNameFree refuses a name whose push may have arrived before, from any run.
func tagNameFree(ctx context.Context, tx pgx.Tx, account int64, v ReleaseTag) error {
	var state, by string
	err := tx.QueryRow(ctx, `SELECT state, run_id::text FROM release_tag_requests WHERE account_id = $1 AND repo = $2 AND tag = $3
		AND state IN ('dispatched', 'published', 'mismatch', 'unknown')`, account, v.Repo, v.Name).Scan(&state, &by)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return conflict("%s was already sent by run %s (%s). Its name is not used again: publish the next gateway-v<N>.", v.Name, by, state)
}

type tagAskShownKey struct{}

// withTagAskShown says the approver decides on ask's own panel. Only an approval of a tag reads it, so that
// every other sign-off is answered as before, whatever the run asked for its other steps.
func withTagAskShown(ctx context.Context, ask int64) context.Context {
	return context.WithValue(ctx, tagAskShownKey{}, ask)
}

// checkTagApproval refuses an approval of an ask for a tag that does not show it is meant for that tag: it
// brings the id of that very ask, or its text names the tag. The inline MCP Apps panel brings the id
// (DecideSignoffInline). The run page's Approve button does not send askEventId, so there the owner types
// "Publish <tag>": on purpose, as an approval of a branch, sent as the run asked again, would else approve the tag.
func checkTagApproval(ctx context.Context, tx pgx.Tx, r run, text string) error {
	if !onSignoffStep(r) {
		return nil
	}
	ask, _, _, err := currentSignoffAsk(ctx, tx, r)
	if err != nil || ask == 0 {
		return err
	}
	var name string
	err = tx.QueryRow(ctx, `SELECT tag FROM release_tag_requests WHERE ask_event_id = $1`, ask).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if signoffHoldFrom(ctx) != "" {
		return conflict("an approval to publish a release tag takes no hold: what was reviewed is the state now")
	}
	words := strings.FieldsFunc(text, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) && c != '-' })
	shown, _ := ctx.Value(tagAskShownKey{}).(int64)
	if shown == ask || expectedAskEventIDFrom(ctx) == ask || slices.Contains(words, name) {
		return nil
	}
	return conflict("this ask publishes the release tag %s and lands no branch: approve it with a text that names the tag, such as \"Publish %s\"", name, name)
}

// approveTag records that event approved the tag that ask names, if it names one.
func (e *Engine) approveTag(ctx context.Context, tx pgx.Tx, ask, event int64) error {
	_, err := tx.Exec(ctx, `UPDATE release_tag_requests SET state = 'approved', approved_at = $2, approved_event_id = $3
		WHERE ask_event_id = $1 AND state = 'requested'`, ask, e.Now(), event)
	return err
}

// refuseBranchOnTag refuses a branch land of r when what its sign-off approved is a tag.
func refuseBranchOnTag(ctx context.Context, tx pgx.Tx, r run) error {
	var name string
	err := tx.QueryRow(ctx, `SELECT t.tag FROM (SELECT ask_event_id FROM signoff_changes WHERE run_id = $1 ORDER BY id DESC LIMIT 1) c
		JOIN release_tag_requests t ON t.ask_event_id = c.ask_event_id`, r.ID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return conflict("This run's sign-off is for the release tag %s, not for a branch. Do not push a branch. Publish the tag with intelligence workflow land --run %s --tag %s.", name, r.ID, name)
}

// landTag is a land move that carries a tag.
func (e *Engine) landTag(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	v := *m.Tag
	if m.Train || m.Check != nil || m.Change != nil {
		return "", bad("a land is of a branch or of a release tag, not of both.")
	}
	switch v.Phase {
	case TagPhaseDispatch:
		return e.dispatchTag(ctx, tx, r, v)
	case TagPhaseOutcome:
		return e.recordTagOutcome(ctx, tx, r, v)
	}
	return "", bad("the CLI publishes a release tag: run intelligence workflow land --run %s --tag <tag> in the run's worktree.", r.ID)
}

// dispatchTag uses r's approval of a tag up, and so allows the host one push of one object. Every refusal
// comes before that and leaves the approval as it was; nothing after it gives the approval back.
func (e *Engine) dispatchTag(ctx context.Context, tx pgx.Tx, r run, v ReleaseTag) (string, error) {
	if !onLandStep(r) {
		return "", conflict("A release tag is published at a step with id %q; this run is at step %d.", LandStepID, r.Step+1)
	}
	if _, err := e.tagStands(ctx, tx, r, v); err != nil {
		return "", err
	}
	t, err := latestTagRow(ctx, tx, r.ID, "")
	if err != nil {
		return "", err
	}
	switch {
	case t == nil:
		return "", conflict("No approval to publish a release tag. A sign-off of a change, a note or a dry run is none: ask at the sign-off step with --tag.")
	case t.tag != v.Name:
		return "", conflict("The approval is for %s, not for %s.", t.tag, v.Name)
	case t.state == TagStateRequested:
		return "", conflict("The release tag %s is asked for and not approved.", t.tag)
	case t.state != TagStateApproved:
		return "", conflict("The approval of %s is used up (%s): an approval is good for one push. Ask again.", t.tag, t.state)
	case t.repo != v.Repo:
		return "", conflict("The approval is for %s, not for %s.", t.repo, v.Repo)
	case t.target != v.Target:
		return "", conflict("The approval of %s is for %s, not for %s.", t.tag, t.target, v.Target)
	case t.main != v.Main:
		return "", conflict("Main is at %s, not at the reviewed %s: review the release again.", v.Main, t.main)
	case t.live != v.Live:
		return "", conflict("Live is at %s, not at the reviewed %s: review the release again.", v.Live, t.live)
	case !SameCommits(t.intervening, v.Intervening):
		return "", conflict("The commits after %s are not those the approval accounts for: review the release again.", t.target)
	case v.CISha != t.target || len(v.CI) == 0 || slices.Contains(v.CI, ""):
		return "", conflict("No passing CI is shown for %s.", t.target)
	case !runner.FullCommitID(v.Object) || v.Object == t.target:
		return "", conflict("No annotated tag object is named.")
	case v.DryRun != "refs/tags/"+t.tag:
		return "", conflict("The dry run did not name refs/tags/%s alone.", t.tag)
	}
	// The approval stands while its ask is the latest and the run has not gone back since.
	var stands bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM land_approvals a JOIN signoff_changes c ON c.id = a.change_id
			JOIN release_tag_requests t ON t.ask_event_id = c.ask_event_id AND t.approved_event_id = c.approved_event_id
		WHERE t.id = $1 AND a.run_id = $2 AND NOT EXISTS (SELECT 1 FROM workflow_run_events d
			WHERE d.run_id = a.run_id AND d.kind = 'denied' AND d.id > c.approved_event_id))`, t.id, r.ID).Scan(&stands); err != nil {
		return "", err
	}
	if !stands {
		return "", conflict("The approval of %s no longer stands: the run asked again, went back or was denied since.", t.tag)
	}
	// As a land's reservation: one tag or branch of the repository at a time.
	k := queueRepo{r.Account, t.repo}
	if err := lockLandRepo(ctx, tx, k); err != nil {
		return "", err
	}
	// A tag waits only for a live lease. It does not reap expired ones.
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases WHERE account_id = $1 AND repo = $2 AND released_at IS NULL AND expires_at > $3)
		OR EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state = 'releasing' AND release_phase IN ('reserved', 'pushing', 'uncertain'))`,
		k.account, k.repo, e.Now()).Scan(&busy); err != nil {
		return "", err
	}
	if busy {
		return "", conflict("A branch land of %s is under way, which moves main. Nothing was pushed: run this again when it is over.", t.repo)
	}
	if err := tagNameFree(ctx, tx, r.Account, v); err != nil {
		return "", err
	}
	evidence, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	tag, err := tx.Exec(ctx, `UPDATE release_tag_requests SET state = 'dispatched', dispatched_at = $2, dispatch_agent_id = $3, tag_object = $4, evidence = $5
		WHERE id = $1 AND state = 'approved'`, t.id, e.Now(), callerAgentIDFrom(ctx), v.Object, evidence)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", conflict("The approval of %s is used up.", t.tag)
	}
	return fmt.Sprintf("Approval used: one push of %s is allowed.", t.tag),
		e.event(ctx, tx, r, "tag_dispatched", ptr(r.Step), nil, fmt.Sprintf("Allowed one push of %s (tag object %s) at %s on %s.", t.tag, v.Object, t.target, t.repo))
}

// recordTagOutcome keeps the receipt of the one push. A result that is not known may be settled later by
// what the remote shows; every other one is final.
func (e *Engine) recordTagOutcome(ctx context.Context, tx pgx.Tx, r run, v ReleaseTag) (string, error) {
	if !runner.ValidGatewayTag(v.Name) {
		return "", bad("%q is not a gateway release tag.", truncate(v.Name, 100))
	}
	t, err := latestTagRow(ctx, tx, r.ID, v.Name)
	if err != nil {
		return "", err
	}
	if t == nil || (t.state != TagStateDispatched && t.state != runner.TagUnknown) {
		return "", conflict("No push of %s waits for its result.", v.Name)
	}
	oid := func(s string) bool { return s == "" || runner.FullCommitID(s) }
	if v.Object != t.object || !oid(v.RemoteObject) || !oid(v.RemoteTarget) {
		return "", conflict("That is not the result of the push that was allowed.")
	}
	outcome, detail := v.Outcome, truncate(strings.TrimRight(strings.TrimSpace(v.Detail), "."), 2000)
	switch outcome {
	case runner.TagPublished:
		if v.RemoteObject != t.object || v.RemoteTarget != t.target {
			outcome, detail = runner.TagMismatch, "the receipt is not of the approved tag; "+detail
		}
	case runner.TagMismatch, runner.TagUnknown:
	case runner.TagRejected, runner.TagNotSent:
		if t.state != TagStateDispatched {
			return "", conflict("The push of %s may have arrived: only what the remote shows settles it.", t.tag)
		}
	default:
		return "", bad("%q is no result of a tag's push.", truncate(outcome, 100))
	}
	if _, err := tx.Exec(ctx, `UPDATE release_tag_requests SET state = $2, remote_object = $3, remote_target = $4, detail = $5, finished_at = $6 WHERE id = $1`,
		t.id, outcome, v.RemoteObject, v.RemoteTarget, detail, e.Now()); err != nil {
		return "", err
	}
	msg := fmt.Sprintf(map[string]string{
		runner.TagPublished: "Published %s at %s.",
		runner.TagRejected:  "Not published: the remote refused %s at %s. The approval is used up.",
		runner.TagNotSent:   "Not published: nothing was sent of %s at %s. The approval is used up.",
		runner.TagMismatch:  "Wrong tag on the remote for %s at %s. It was left as it is: a person has to look.",
		runner.TagUnknown:   "Not known whether %s at %s was published. Do not push it again: land --tag only reads the remote now.",
	}[outcome], t.tag, t.target)
	if detail != "" {
		msg += " " + detail + "."
	}
	return msg, e.event(ctx, tx, r, "tag_"+outcome, ptr(r.Step), nil, msg)
}
