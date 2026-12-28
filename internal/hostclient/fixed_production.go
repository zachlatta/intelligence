package hostclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Production rebuilds (docs/workflows.md#production-rebuilds): one more build of a commit whose
// deployment failed. The server lets it go only with a recorded clearance. This host looks at main, CI, the live
// version and the provider's queue just before it asks, and afterwards follows the build and the watch.

const FixedProductionRetry = "production_retry"

// ProductionRetry is what a bot names, and what the server adds from the app's record.
type ProductionRetry struct {
	App        string `json:"app"`
	Release    string `json:"release"`
	Commit     string `json:"commit"`
	Deployment string `json:"deployment"` // the failed one

	Target *ProductionTarget `json:"target,omitempty"` // the server's: refused in a request
}

type ProductionTarget struct {
	ProviderID   string    `json:"providerId"`
	Repo         string    `json:"repo"`
	Branch       string    `json:"branch"`
	HealthURL    string    `json:"healthUrl"`
	WatchMinutes int       `json:"watchMinutes"`
	LiveAt       time.Time `json:"liveAt,omitzero"` // follow: since when the commit is known to be live
	SeenAt       time.Time `json:"seenAt,omitzero"` // follow: when a look last found it healthy
}

var (
	coolifyIDRe     = regexp.MustCompile(`^[a-z0-9]{20,32}$`)
	fixedBranchRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	coolifyQueuedRe = regexp.MustCompile(`(?m)^queued deployment ([a-z0-9]{20,32}) `)
	coolifyDeniedRe = regexp.MustCompile(`"status":\s*"(skipped|queue_full)"`)
)

// Check says why p does not name one failed deployment, if it does not.
func (p ProductionRetry) Check() error {
	switch {
	case !fixedSkillRe.MatchString(p.App):
		return errors.New("production.app is the app's name, as production_apps has it")
	case strings.TrimSpace(p.Release) == "" || len(p.Release) > 200 || strings.ContainsAny(p.Release, "\r\n\x00"):
		return errors.New("production.release names the approved release, in one line")
	case !gitCommitSHARe.MatchString(p.Commit):
		return errors.New("production.commit is the full 40-character commit on main")
	case !coolifyIDRe.MatchString(p.Deployment):
		return errors.New("production.deployment is the failed deployment's id")
	}
	return nil
}

func (p ProductionRetry) checkTarget() error {
	if err := p.Check(); err != nil {
		return err
	}
	if p.Target == nil {
		return errors.New("production has no target")
	}
	return p.Target.Check()
}

func (t ProductionTarget) Check() error {
	u, err := url.Parse(t.HealthURL)
	switch {
	case !coolifyIDRe.MatchString(t.ProviderID):
		return errors.New("providerId is the app's id at the deployment provider")
	case !fixedRepoRe.MatchString(t.Repo):
		return errors.New("repo is the GitHub repository, as owner/name")
	case !fixedBranchRe.MatchString(t.Branch) || strings.Contains(t.Branch, ".."):
		return errors.New("branch is the branch that is deployed")
	case err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.User != nil:
		return errors.New("healthUrl is the app's health page, with no login in it")
	case t.WatchMinutes < 1 || t.WatchMinutes > 240:
		return errors.New("watchMinutes is 1 to 240")
	}
	return nil
}

type health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

func (h health) runs(commit string) bool {
	return h.Status == "ok" && len(h.Version) >= 7 && strings.HasPrefix(commit, h.Version)
}

func (h health) String() string {
	return fmt.Sprintf("version %s, status %s", cmp.Or(h.Version, "unknown"), cmp.Or(h.Status, "unknown"))
}

// ReadHealth keeps the address out of its errors: a run's record would show it.
func ReadHealth(ctx context.Context, page string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
	if err != nil {
		return nil, errors.New("the health page's address is not right")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.New("the health page did not answer") // the error would name the host
	}
	defer func() { _ = res.Body.Close() }()
	return io.ReadAll(io.LimitReader(res.Body, 64<<10))
}

func (f *FixedActions) health(ctx context.Context, t ProductionTarget) (health, error) {
	var h health
	b, err := f.Health(ctx, t.HealthURL)
	if err != nil {
		return h, err
	}
	if json.Unmarshal(b, &h) != nil {
		return h, errors.New("the health page's answer could not be read")
	}
	return h, nil
}

// coolify asks the provider's database one of the two questions below. What goes in it was checked to be ids.
func (f *FixedActions) coolify(ctx context.Context, sql string, v any) error {
	if f.ProductionTools == "" {
		return errors.New("this host has no production tools set (HOST_PRODUCTION_TOOLS)")
	}
	out, stderr, err := f.Exec(ctx, nil, filepath.Join(f.ProductionTools, "coolify-sql"), sql)
	if err != nil {
		return fmt.Errorf("the deployment queue could not be read: %s", providerError(stderr, err))
	}
	if json.Unmarshal(out, v) != nil {
		return errors.New("the deployment queue's answer could not be read")
	}
	return nil
}

type deployQueue struct {
	Newest string `json:"newest"`
	Status string `json:"status"`
	Commit string `json:"commit"`
	Builds int    `json:"builds"` // of the commit, ever
	Busy   int    `json:"busy"`   // deployments queued or running, of any app
}

func deployQueueSQL(p ProductionRetry) string {
	return fmt.Sprintf(`with q as (select d.* from application_deployment_queues d join applications a on a.id::text = d.application_id::text where a.uuid = '%s'),
newest as (select * from q order by id desc limit 1)
select json_build_object('newest', coalesce((select deployment_uuid from newest), ''), 'status', coalesce((select status from newest), ''),
'commit', coalesce((select commit from newest), ''), 'builds', (select count(*) from q where commit = '%s'),
'busy', (select count(*) from application_deployment_queues where status in ('queued', 'in_progress')))`, p.Target.ProviderID, p.Commit)
}

type providerBuild struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Since  int64  `json:"since"` // Unix seconds
}

func deploymentsSQL(p ProductionRetry) string {
	return fmt.Sprintf(`select coalesce(json_agg(json_build_object('id', d.deployment_uuid, 'status', d.status, 'since', extract(epoch from d.created_at)::bigint) order by d.id), '[]')
from application_deployment_queues d join applications a on a.id::text = d.application_id::text
where a.uuid = '%s' and d.commit = '%s' and d.deployment_uuid <> '%s'`, p.Target.ProviderID, p.Commit, p.Deployment)
}

// startProduction looks at everything that could have changed since the clearance, asks for the grant and
// starts the build once.
func (f *FixedActions) startProduction(ctx context.Context, command string, a FixedActionArgs, p ProductionRetry) (FixedActionResult, error) {
	t := *p.Target
	var main struct {
		SHA string `json:"sha"`
	}
	if err := f.github(ctx, fmt.Sprintf("repos/%s/commits/%s", t.Repo, t.Branch), &main); err != nil {
		return FixedActionResult{}, err
	}
	if main.SHA != p.Commit {
		return refused("%s is at %s now: the release is superseded.", t.Branch, main.SHA), nil
	}
	var ci struct {
		Total int     `json:"total_count"`
		Runs  []ghRun `json:"workflow_runs"`
	}
	if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&per_page=100", t.Repo, p.Commit), &ci); err != nil {
		return FixedActionResult{}, err
	}
	passed := 0
	for _, r := range ci.Runs {
		switch {
		case r.Status != "completed":
			return refused("CI of the commit has not finished (run %d).", r.ID), nil
		case r.Conclusion == "success":
			passed++
		case r.Conclusion != "skipped" && r.Conclusion != "neutral":
			return refused("CI of the commit did not pass (run %d: %s).", r.ID, r.Conclusion), nil
		}
	}
	if passed == 0 || ci.Total > len(ci.Runs) {
		return refused("CI of the commit cannot be told to have passed."), nil
	}
	live, err := f.health(ctx, t)
	if err != nil {
		return FixedActionResult{}, err
	}
	switch {
	case live.runs(p.Commit):
		return refused("The commit is live already."), nil
	case live.Status != "ok" || live.Version == "":
		return refused("Production is not healthy (%s): that is for its owner, not for a rebuild.", live), nil
	}
	var q deployQueue
	if err := f.coolify(ctx, deployQueueSQL(p), &q); err != nil {
		return FixedActionResult{}, err
	}
	switch {
	case q.Newest != p.Deployment || q.Commit != p.Commit:
		return refused("The app's newest deployment is another one (%s).", cmp.Or(q.Newest, "none")), nil
	case q.Status != "failed":
		return refused("The deployment has not failed (%s).", q.Status), nil
	case q.Builds != 1:
		return refused("The commit was built %d times already: its one retry is used.", q.Builds), nil
	case q.Busy != 0:
		return refused("Busy: %d deployments are queued or running.", q.Busy), nil
	}
	if r, ok := f.grant(ctx, a, command); !ok {
		return r, nil
	}
	out, stderr, err := f.Exec(ctx, nil, filepath.Join(f.ProductionTools, "coolify-tinker"), "deploy", t.ProviderID, "--commit", p.Commit)
	switch m := coolifyQueuedRe.FindSubmatch(out); {
	case coolifyDeniedRe.Match(out):
		return FixedActionResult{Outcome: FixedFailed, Summary: "The provider did not queue the build: " + clipLine(string(out))}, nil
	case m != nil:
		return FixedActionResult{Dispatched: true, Receipt: map[string]string{"deployment": string(m[1]), "liveBefore": live.Version},
			Summary: fmt.Sprintf("The provider queued deployment %s.", m[1])}, nil
	}
	return FixedActionResult{Receipt: map[string]string{"liveBefore": live.Version}, Summary: "The provider's answer was lost: " + providerError(stderr, err)}, nil
}

// lookProduction finds the build that came after the failed one, then whether its commit is live, then
// whether it stays so for the watch.
func (f *FixedActions) lookProduction(ctx context.Context, a FixedActionArgs, p ProductionRetry, late bool) (FixedActionResult, error) {
	t := *p.Target
	if !t.LiveAt.IsZero() {
		return f.watchProduction(ctx, p)
	}
	var builds []providerBuild
	if err := f.coolify(ctx, deploymentsSQL(p), &builds); err != nil {
		return FixedActionResult{}, err
	}
	var ours []providerBuild
	for _, d := range builds {
		if !time.Unix(d.Since, 0).Before(a.GrantedAt.Add(-fixedClockSkew)) {
			ours = append(ours, d)
		}
	}
	switch {
	case len(ours) == 0:
		r := FixedActionResult{Summary: "The provider shows no new build of the commit."}
		if late {
			r.Outcome = FixedUnknown
			r.Summary += " It was not started again."
		}
		return r, nil
	case len(ours) > 1:
		return FixedActionResult{Outcome: FixedUnknown, Summary: fmt.Sprintf("The provider shows %d builds of the commit since: somebody else started one too.", len(ours))}, nil
	}
	d := ours[0]
	r := FixedActionResult{Receipt: map[string]string{"deployment": d.ID, "build": d.Status}}
	switch {
	case d.Status == "queued" || d.Status == "in_progress":
		r.Summary = fmt.Sprintf("Deployment %s is %s.", d.ID, strings.ReplaceAll(d.Status, "_", " "))
		return r, nil
	case d.Status != "finished":
		r.Outcome = FixedFailed
		r.Summary = fmt.Sprintf("The build failed: deployment %s ended as %s. What was live before stays. Handed back to the release owner, with no other retry.", d.ID, d.Status)
		return r, nil
	}
	h, err := f.health(ctx, t)
	if err != nil {
		return r, err
	}
	if !h.runs(p.Commit) {
		r.Summary = fmt.Sprintf("Deployment %s finished, and the commit is not live (%s).", d.ID, h)
		return r, nil
	}
	r.Live, r.Receipt["live"], r.Receipt[WatchedAt] = true, h.Version, time.Now().UTC().Format(time.RFC3339)
	r.Summary = fmt.Sprintf("Deployment %s finished and commit %s is live. Watching it for %d minutes.", d.ID, p.Commit, t.WatchMinutes)
	return r, nil
}

// WatchedAt is the receipt's time of the last look that found the commit healthy. The server hands it to the
// next one, and longer than maxWatchGap between two is no watch.
const (
	WatchedAt   = "watchedAt"
	maxWatchGap = 20 * time.Minute
)

// watchFailures is how many looks in a row have to find production wrong.
const watchFailures = 3

func (f *FixedActions) watchProduction(ctx context.Context, p ProductionRetry) (FixedActionResult, error) {
	t := *p.Target
	said := ""
	for try := 1; ; try++ {
		h, err := f.health(ctx, t)
		if err == nil && h.runs(p.Commit) {
			break
		}
		if said = h.String(); err != nil {
			said = err.Error()
		}
		if try == watchFailures {
			return FixedActionResult{Outcome: FixedFailed, Receipt: map[string]string{"watch": "failed"},
				Summary: "The build went live, and the watch failed: " + said + ". Handed back to the release owner: nothing was rolled back or built again."}, nil
		}
		select {
		case <-ctx.Done():
			return FixedActionResult{}, ctx.Err()
		case <-time.After(f.poll()):
		}
	}
	if gap := time.Since(t.SeenAt); gap > maxWatchGap {
		return FixedActionResult{Outcome: FixedUnknown, Receipt: map[string]string{"watch": "incomplete"},
			Summary: fmt.Sprintf("The build went live and the commit is healthy now, but nothing looked at it for %d minutes: the watch is not complete. Handed back to the release owner.", int(gap.Minutes()))}, nil
	}
	watched := time.Since(t.LiveAt)
	if watched < time.Duration(t.WatchMinutes)*time.Minute {
		return FixedActionResult{Receipt: map[string]string{WatchedAt: time.Now().UTC().Format(time.RFC3339)}, Summary: "Live and healthy, watched for " + strconv.Itoa(int(watched.Minutes())) + " minutes."}, nil
	}
	return FixedActionResult{Outcome: FixedSucceeded, Receipt: map[string]string{"watch": "passed"},
		Summary: fmt.Sprintf("Commit %s is live, and stayed healthy for the whole watch of %d minutes.", p.Commit, t.WatchMinutes)}, nil
}
