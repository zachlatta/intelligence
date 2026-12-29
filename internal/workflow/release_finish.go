package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A release that stopped on a CI job after its push leaves its changes on the branch, and their runs at
// land. Once the job passed on a second try, such a run may finish (next) on what the server reads then.
// The release stays failed: its verdict, reason, lease and queue are as they were, and an event of the run
// says what was read. Everything else that leaves land stays refused.

const (
	// finishedAfterFailure is the event of a run that finished so.
	finishedAfterFailure = "finished_after_failed_release"
	// failedPostCheck begins the reason of a release that stopped on one of its checks.
	failedPostCheck = "failed deployment check: "
	// deliveryReadTime is how long all the reading may take, and deliveryReadStands how old it may be, from
	// its beginning, as the run finishes on it. The command waits a minute for the whole move, and a run's
	// container may take 18 seconds of that before the server hears of it.
	deliveryReadTime   = 20 * time.Second
	deliveryReadStands = time.Minute
	// waitToRetry ends a refusal that may be over later: GitHub answers only a few tries an hour.
	waitToRetry = ". Wait a while before you try again: GitHub answers only a few tries an hour"
)

// DeliveryReads is how the server reads for itself what became of a delivered commit. An error proves
// nothing. A nil one reads nothing, and then no run finishes on it.
type DeliveryReads struct {
	// Branch says what repo's branch has of the delivered range base..commit.
	Branch func(ctx context.Context, repo, branch, base, commit string) (BranchReading, error)
	// Tip says where repo's branch is now ("" for its default one), and whether it has commit.
	Tip func(ctx context.Context, repo, branch, commit string) (BranchTip, error)
	// CI gives a reader that keeps no earlier answer. It is asked for ci:<job>, as a release host is.
	CI func(repo string) func(ctx context.Context, commit, name string) (hostclient.TrainObservation, error)
	// Live is the commit that a release's health name says is live, only while it is healthy.
	Live func(ctx context.Context, health string) (commit string, err error)
}

// BranchTip is a branch as it was at Tip.
type BranchTip struct {
	Branch, Tip string
	Contains    bool // the commit asked for is in its history
}

type BranchCommit struct {
	SHA     string
	Parents []string
	Message string
}

// BranchReading is a branch as it was at Tip. What follows Contains is there only when that is true, and
// is whole: a list or a tree that was cut short is an error of the reader's.
type BranchReading struct {
	Tip      string
	Contains bool
	Own      []BranchCommit // base..commit
	Since    []BranchCommit // commit..Tip
	// Each file's mode and content id at base, at commit and at Tip. Not read when Since is empty.
	Before, After, Now map[string]string
}

// has says whether the branch's commit sha has commit in its history. Since is all that is on the branch
// and not in commit's own history, so the way from sha to commit is in it.
func (b BranchReading) has(commit, sha string) bool {
	since := make(map[string][]string, len(b.Since))
	for _, c := range b.Since {
		since[c.SHA] = c.Parents
	}
	seen := map[string]bool{}
	for next := []string{sha}; len(next) > 0; next = next[1:] {
		at := next[0]
		if at == commit {
			return true
		}
		if parents, ok := since[at]; ok && !seen[at] {
			seen[at] = true
			next = append(next, parents...)
		}
	}
	return false
}

var (
	commitTokenRe = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
	// revertsRe is a message that names the commit it reverts, as git revert's does.
	revertsRe = regexp.MustCompile(`\brevert(?:s|ed|ing)?(?:\s+commits?)?\s+[0-9a-f]{7,40}\b`)
)

// takenBack says what on the branch took the delivery back, or may have; "" when nothing did.
//
// Two signs count, as each misses what the other sees. A later commit's message says that it reverts one
// of the delivered commits: git revert's own, by commit or by title, and the land service's (verify.go).
// Or a file that the delivery changed is again as it was before it, whatever the message: also the merge
// queue's take-back, whose message names no commit. A revert that names nothing cannot be told from one of
// this delivery. A later commit that puts the change back again does not count: a person looks at that.
func (b BranchReading) takenBack(commit string) string {
	if !slices.ContainsFunc(b.Own, func(c BranchCommit) bool { return c.SHA == commit }) {
		return "it is not known which commits it delivered"
	}
	for _, c := range b.Since {
		message := strings.ToLower(c.Message)
		if !strings.Contains(message, "revert") {
			continue
		}
		named := commitTokenRe.FindAllString(message, -1)
		for _, own := range b.Own {
			title, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(own.Message)), "\n")
			if slices.ContainsFunc(named, func(s string) bool { return strings.HasPrefix(own.SHA, s) }) || title != "" && strings.Contains(message, `"`+title+`"`) {
				return fmt.Sprintf("commit %s reverts %s of it", shortSha(c.SHA), shortSha(own.SHA))
			}
		}
		if strings.HasPrefix(strings.TrimSpace(message), "revert") && !revertsRe.MatchString(message) {
			return fmt.Sprintf("commit %s is a revert that does not say of what", shortSha(c.SHA))
		}
	}
	if len(b.Since) == 0 {
		return ""
	}
	if len(b.Before) == 0 || len(b.After) == 0 || len(b.Now) == 0 {
		return "it is not known what is in its files now"
	}
	files := maps.Clone(b.Before)
	maps.Copy(files, b.After)
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if b.Before[file] != b.After[file] && b.Now[file] == b.Before[file] {
			return fmt.Sprintf("%s is again as it was before it", file)
		}
	}
	return ""
}

// standingDelivery picks the delivery q that r's land step stands on, with its verification v and its
// release t: that of this delivery, never an earlier one of the same run.
const standingDelivery = ` FROM repo_land_requests q LEFT JOIN repo_deploy_verifications v ON v.land_request_id=q.id AND v.run_id=q.run_id AND v.sha=q.landed_sha
 LEFT JOIN repo_merge_trains t ON t.id=q.train_id
 WHERE q.run_id=$1 AND q.step=$2 AND q.handover IS NOT NULL AND (q.status='landing' OR q.landed_sha<>'' OR (q.status='failed' AND q.lease_id IS NOT NULL))
 AND (q.status='landing' OR NOT EXISTS(SELECT 1 FROM signoff_changes c WHERE c.run_id=q.run_id AND c.id>(q.handover->>'Change')::bigint AND c.approved_at IS NOT NULL))
 ORDER BY q.id DESC LIMIT 1`

// failedDelivery is a delivery that is recorded as failed, as it is stored.
type failedDelivery struct {
	Request                    int64
	Status, Kind, Repo         string
	Sha, Base, Landed, Detail  string
	Ended                      *time.Time
	Verdict, Why               string // of its verification
	Reverted                   bool
	Phase, TrainBase, TrainTip string
	Build                      runner.TrainBuild
	Samples                    map[string]trainSample // of its watch
	Print                      string                 // another one when anything of it changed, but for the owner's clearing of the release
}

// failedDeliveryOf is the failed delivery that r stands on; nil when it stands on none, or on another one.
func failedDeliveryOf(ctx context.Context, q rowQuerier, r run) (*failedDelivery, error) {
	var d failedDelivery
	err := q.QueryRow(ctx, `SELECT q.id,q.status,q.kind,q.repo,q.sha,q.base_sha,q.landed_sha,q.detail,q.finished_at,coalesce(v.status,''),coalesce(v.detail,''),
 coalesce(v.revert_sha<>'' OR v.revert_request_id IS NOT NULL,false),coalesce(t.release_phase,''),coalesce(t.base_sha,''),coalesce(t.tip_sha,''),
 coalesce(t.release_build,'{}'),coalesce(t.release_samples,'{}'),
 md5(jsonb_build_array(to_jsonb(q)-'release_told',to_jsonb(v),t.id,t.base_sha,t.tip_sha,t.release_build,t.release_lease)::text)`+standingDelivery, r.ID, r.Step).
		Scan(&d.Request, &d.Status, &d.Kind, &d.Repo, &d.Sha, &d.Base, &d.Landed, &d.Detail, &d.Ended, &d.Verdict, &d.Why,
			&d.Reverted, &d.Phase, &d.TrainBase, &d.TrainTip, &d.Build, &d.Samples, &d.Print)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if d.Status != landFailed || d.Verdict == verifyVerifying {
		return nil, nil
	}
	// What is read of a release after it stopped is not its watch's: it is kept beside, as now:<name>.
	maps.DeleteFunc(d.Samples, func(name string, _ trainSample) bool { return strings.HasPrefix(name, "now:") })
	d.Print = runner.TrainDigest([]any{d.Print, d.Samples})
	return &d, nil
}

// jobs are the CI jobs that the rules pinned for the release ask for, as its checks name them.
func (d failedDelivery) jobs() []string {
	var jobs []string
	for _, check := range d.Build.Post {
		if strings.HasPrefix(check, "ci:") && !slices.Contains(jobs, check) {
			jobs = append(jobs, check)
		}
	}
	return jobs
}

// otherStop says why what is stored of the stop is not a failure of CI alone, "" when it is. The reason
// names one failed check, so the samples of that look are read for the others. A check that still waited
// then did not fail.
func (d failedDelivery) otherStop(runID string) string {
	failed, onCheck := strings.CutPrefix(d.Detail, failedPostCheck)
	b, jobs := d.Build, d.jobs()
	switch {
	case d.Kind != "land" || !commitRe.MatchString(d.Landed) || !commitRe.MatchString(d.Base):
		return "nothing says that its commit landed"
	case d.Reverted:
		return "the land service took it back"
	case !onCheck || !strings.HasPrefix(failed, "ci:") || d.Verdict != verifyFailed || d.Why != d.Detail:
		return "the release did not stop on a CI job"
	case !slices.Contains([]string{"stopped", "blocked", "closed"}, d.Phase):
		return "the release is not over"
	case b.Train.Tip != d.Landed || b.Train.Base != d.Base || d.TrainTip != d.Landed || d.TrainBase != d.Base ||
		!slices.ContainsFunc(b.Train.Items, func(i runner.PlanOutcome) bool { return i.RunID == runID && i.Sha == d.Sha }):
		return "the records of the release do not fit together"
	case len(jobs) == 0:
		return "the release watched no CI job"
	case !slices.Contains(jobs, failed):
		return "the release did not watch " + failed + ", which it stopped on"
	case d.Samples[failed].Head != d.Landed || d.Samples[failed].Result != "fail":
		return "the release has no failed result of " + failed
	}
	for _, name := range b.Rules.CI {
		if !slices.Contains(b.Post, "ci:"+name) {
			return "the release did not watch ci:" + name + ", which its rules ask for"
		}
	}
	for _, name := range b.Post {
		if _, ok := d.Samples[name]; !ok {
			return "the release has no result of " + name
		}
	}
	for _, name := range slices.Sorted(maps.Keys(d.Samples)) {
		if d.Samples[name].Result == "fail" && !strings.HasPrefix(name, "ci:") {
			return "the release failed " + name + " too"
		}
	}
	return ""
}

// deliveryReading is what the server read of a failed delivery, before the transaction that uses it.
type deliveryReading struct {
	run     string
	of      failedDelivery
	from    time.Time
	refused string // the condition that does not hold; "": all of them do
	text    string // what was read
	used    bool   // the run finishes on it: its delivery was still the same, in that transaction
}

type deliveryReadingKey struct{}

func deliveryReadingFrom(ctx context.Context) *deliveryReading {
	v, _ := ctx.Value(deliveryReadingKey{}).(*deliveryReading)
	return v
}

// finishedDelivery is the failed delivery that runID finishes on in this transaction; nil when there is none.
func finishedDelivery(ctx context.Context, runID string) *failedDelivery {
	if v := deliveryReadingFrom(ctx); v != nil && v.used && v.run == runID {
		return &v.of
	}
	return nil
}

// readFailedDelivery reads what a finish of runID on a failed delivery needs. It holds no transaction and
// no lock. Any other run is asked nothing about.
func (e *Engine) readFailedDelivery(ctx context.Context, host, runID string) (context.Context, error) {
	r, err := scanRun(e.p.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.host = $2", runID, host))
	if err != nil {
		return ctx, err
	}
	if !onLandStep(r) || !slices.Contains([]string{Running, Stalled, WaitingGateway, WaitingQuota}, r.Status) {
		return ctx, nil
	}
	d, err := failedDeliveryOf(ctx, e.p, r)
	if err != nil || d == nil {
		return ctx, err
	}
	v := &deliveryReading{run: r.ID, of: *d, from: e.Now()}
	if v.refused = d.otherStop(r.ID); v.refused == "" {
		v.text, v.refused = e.readDelivery(ctx, *d, v.from)
	}
	return context.WithValue(ctx, deliveryReadingKey{}, v), nil
}

// hasDeliveryReads reports whether server-side branch, CI, and live readers are configured.
func (e *Engine) hasDeliveryReads() bool {
	return e.Delivery.Branch != nil && e.Delivery.CI != nil && e.Delivery.Live != nil
}

// readDeliveryForTrain reuses DeliveryReads to check whether a delivered train is still on the
// branch (not reverted), its CI jobs are all green on their newest attempts, and the live version
// is healthy and includes it. It also returns any fresh CI observations read.
func (e *Engine) readDeliveryForTrain(ctx context.Context, repo string, b runner.TrainBuild, from time.Time) (text, refused string, ciSamples map[string]trainSample) {
	d := failedDelivery{
		Repo:   repo,
		Base:   b.Train.Base,
		Landed: b.Train.Tip,
		Build:  b,
	}
	if !e.hasDeliveryReads() {
		return "", "this server cannot read the branch, CI and the live version", nil
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryReadTime)
	defer cancel()
	ciSamples = map[string]trainSample{}
	ci, jobs := e.Delivery.CI(repo), d.jobs()
	for _, job := range jobs {
		o, err := ci(ctx, d.Landed, job)
		if err != nil || o.Head != d.Landed {
			ciSamples[job] = trainSample{Result: "unknown", At: e.Now()}
			continue
		}
		ciSamples[job] = trainSample{Head: o.Head, Result: o.Result, At: o.At}
	}
	text, refused = e.readDelivery(ctx, d, from)
	return text, refused, ciSamples
}

// readDelivery reads the branch, CI and the live version, and gives what it saw, or what does not hold.
func (e *Engine) readDelivery(ctx context.Context, d failedDelivery, from time.Time) (text, refused string) {
	ask, rules, commit := e.Delivery, d.Build.Rules, shortSha(d.Landed)
	if ask.Branch == nil || ask.CI == nil || ask.Live == nil {
		return "", "this server cannot read the branch, CI and the live version"
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryReadTime)
	defer cancel()
	branch, err := ask.Branch(ctx, d.Repo, rules.Branch, d.Base, d.Landed)
	if err != nil {
		return "", fmt.Sprintf("the branch %s could not be read", rules.Branch) + waitToRetry
	}
	if !branch.Contains {
		return "", fmt.Sprintf("%s is not on %s", commit, rules.Branch)
	}
	if back := branch.takenBack(d.Landed); back != "" {
		return "", fmt.Sprintf("%s may have been taken back on %s: %s", commit, rules.Branch, back)
	}
	ci, jobs := ask.CI(d.Repo), d.jobs()
	for _, job := range jobs {
		o, err := ci(ctx, d.Landed, job)
		switch {
		case err != nil || o.Head != d.Landed:
			return "", fmt.Sprintf("%s on %s could not be read", job, commit) + waitToRetry
		case o.At.Before(from) || o.At.After(e.Now()):
			return "", fmt.Sprintf("the answer about %s on %s is not a new one", job, commit) + waitToRetry
		case o.Result == "fail":
			return "", fmt.Sprintf("the newest attempt of %s on %s is red", job, commit)
		case o.Result != "pass":
			return "", fmt.Sprintf("the newest attempt of %s on %s is not green: it is missing, not finished, skipped or canceled", job, commit) + waitToRetry
		}
	}
	live, err := ask.Live(ctx, rules.Health)
	if err != nil || !commitRe.MatchString(live) {
		return "", "the live version is not healthy, or could not be read" + waitToRetry
	}
	if !branch.has(d.Landed, live) {
		return "", fmt.Sprintf("the live version, %s, does not have %s", shortSha(live), commit) + waitToRetry
	}
	return fmt.Sprintf("%s is on %s, which was at %s, and nothing there was seen to take it back. The live version %s is healthy and has it. "+
		"The newest attempts of the release's CI jobs on it are green: %s.", d.Landed, rules.Branch, branch.Tip, live,
		strings.ReplaceAll(strings.Join(jobs, ", "), "ci:", "")), ""
}

// finishOnReading lets r leave its land step on what was read of its failed delivery, whose standing is
// msg, and records that. The delivery has to be the one that was read. It is over, so nothing but a new
// handover, which waits for r's row, changes it after this look.
func (e *Engine) finishOnReading(ctx context.Context, tx pgx.Tx, r run, msg string) error {
	v := deliveryReadingFrom(ctx)
	if v == nil || v.run != r.ID {
		return conflict("%s", msg)
	}
	no := func(why string) error {
		return conflict("%s. The run cannot finish on what the server reads now: %s.", msg, why)
	}
	d, err := failedDeliveryOf(ctx, tx, r)
	if err != nil {
		return err
	}
	now := e.Now()
	switch {
	case d == nil || d.Print != v.of.Print:
		return no("the delivery changed while it was read" + waitToRetry)
	case v.refused != "":
		return no(v.refused)
	case now.Before(v.from) || now.Sub(v.from) > deliveryReadStands:
		return no("what was read is too old" + waitToRetry)
	}
	if other := d.otherStop(r.ID); other != "" {
		return no(other)
	}
	v.used = true
	ended := "at an unknown time"
	if d.Ended != nil {
		ended = "at " + d.Ended.UTC().Format(time.RFC3339)
	}
	return e.event(ctx, tx, r, finishedAfterFailure, ptr(r.Step), nil, fmt.Sprintf("The release stopped %s (%s) and stays failed. The run finished on what the server read from %s to %s: %s",
		ended, d.Detail, v.from.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), v.text))
}
