package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// HostAuto, as a run's or run proposal's host, lets the queue place the run: on any connected,
// available host of the account's that reports its repository and passes that host's own
// admission check (room). Queued, such a run moves whenever another such host has room and its
// own has none.
const HostAuto = "auto"

// placementRepos are the directories a host must report to take a new run of d with input: a
// fixed project's directory, an explicit repository, a mapped route's directory, or a leading
// "Repo: <dir>" line (optional: only when some host of the account's reports it). A matched
// project with none needs no repository: its finder picks one of the host's. Each is as d's host
// names it (repo_places.go).
func placementRepos(d Definition, input, explicitRepo string) (required []repoRef, optional string, err error) {
	at := func(dir string) []repoRef { return []repoRef{{d.Host, dir}} }
	switch d.Project.Mode {
	case ProjectFixed:
		return at(d.Project.Directory), "", nil
	case ProjectMatch:
		if explicitRepo != "" {
			return at(explicitRepo), "", nil
		}
		return nil, extractRequestedRepoPrefix(input), nil
	case ProjectMap:
		if d.Project.TreeSource != nil {
			return nil, "", bad("host auto cannot place a mapped workflow whose routes come from Git (treeSource): name a host")
		}
		route, err := ResolveProjectRoute(d.Project.Routes, nil, input, "", "")
		if err != nil {
			return nil, "", err
		}
		return at(route.Directory), "", nil
	}
	return nil, "", nil
}

// runPlacementRepos are the projects a host must have to take run r, which has not started: a fixed
// project (r's directory for it once chosen, else its workflow's), the repository it asked for (requested_repo, even before its project
// is selected), its selected repository, and a mapped workflow's tree source. A run still waiting on
// dependencies also needs what its release will check (requestedRepoForRunTx, or a mapped route).
func runPlacementRepos(ctx context.Context, tx pgx.Tx, r run) ([]repoRef, error) {
	var repos []repoRef
	add := func(host, dir string) {
		if ref := (repoRef{host, strings.TrimSpace(dir)}); ref.dir != "" && !slices.Contains(repos, ref) {
			repos = append(repos, ref)
		}
	}
	d := r.Def.normalized()
	if d.Project.Mode == ProjectFixed && (!r.ProjectSelected || r.Repo == "") {
		add(d.Host, d.Project.Directory)
	}
	add(r.Host, r.RequestedRepo)
	if r.ProjectSelected {
		add(r.Host, r.Repo)
	}
	if r.Status == WaitingDependency || r.Status == DependencyBlocked {
		switch d.Project.Mode {
		case ProjectMatch:
			repo, explicit, err := requestedRepoForRunTx(ctx, tx, r)
			if err != nil {
				return nil, err
			}
			if !explicit && repo != "" {
				// Only a hint (a "Repo:" line): required only if some host of the account's has it.
				ok, err := RepoReportedFor(ctx, tx, r.Account, HostAuto, repo)
				if err != nil {
					return nil, err
				}
				if !ok {
					repo = ""
				}
			}
			ref := r.requestedRef(repo, explicit)
			add(ref.host, ref.dir)
		case ProjectMap:
			if d.Project.TreeSource == nil {
				if route, err := ResolveProjectRoute(d.Project.Routes, nil, r.Input, "", ""); err == nil {
					add(d.Host, route.Directory)
				}
			}
		}
	}
	if d.Project.Mode == ProjectMap && d.Project.TreeSource != nil {
		add(d.Host, d.Project.TreeSource.Directory)
	}
	return repos, nil
}

// reportingHosts are account's hosts, by name, that have every one of repos, connected or not.
func reportingHosts(ctx context.Context, tx pgx.Tx, account int64, repos []repoRef) ([]string, error) {
	places, err := loadRepoPlaces(ctx, tx, account)
	if err != nil {
		return nil, err
	}
	var hosts []string
	for host := range places {
		if places.has(host, repos) {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return hosts, nil
}

// lockReleaseQueues takes the queue locks a dependent run's release needs, before its row: its
// host's, and for a run on host auto, those of every host of the account's that reports its
// repository (placeReleasedAuto may move it to one), all in name order.
func (e *Engine) lockReleaseQueues(ctx context.Context, tx pgx.Tx, id, host string) error {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
	if err == nil && r.Runtime == RuntimeContainer {
		return nil // a V2 run waits in its pool, not in a host's queue: the pool scheduler locks its own
	}
	if errors.Is(err, ErrNotFound) || err == nil && !r.HostAuto {
		hosts := []string{host}
		if err == nil {
			if box, err := IsDevbox(ctx, tx, host); err != nil {
				return err
			} else if box { // it may go home instead (offDevbox)
				home, _, err := resolveHomeHost(ctx, tx, r, r.repoRefs())
				if err != nil {
					return err
				}
				if home != "" {
					hosts = append(hosts, home)
				}
			}
		}
		return lockQueues(ctx, tx, hosts...)
	}
	if err != nil {
		return err
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return err
	}
	hosts := []string{host}
	if len(repos) > 0 {
		reporting, err := reportingHosts(ctx, tx, r.Account, repos)
		if err != nil {
			return err
		}
		hosts = append(hosts, reporting...)
	}
	return lockQueues(ctx, tx, hosts...)
}

// placeReleasedAuto places a run on host auto whose dependencies are done, before its release
// checks its repository on its host: on the first connected, available host with its repository
// and room (its own first), else such a host without room (where it queues), else, with none
// connected, a host of the account's that reports it. It stays when its host is one of those, or
// when no host of the account's reports the repository (the release then fails it, saying so).
// The caller holds lockReleaseQueues and the run's row.
func (e *Engine) placeReleasedAuto(ctx context.Context, tx pgx.Tx, r run) (run, error) {
	if !r.HostAuto {
		return r, nil
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil || len(repos) == 0 {
		return r, err // a finder run needs no repository: any host does
	}
	hosts, err := e.eligibleHosts(ctx, tx, r.work(repos))
	if err != nil {
		return r, err
	}
	target := ""
	if len(hosts) > 0 {
		if hosts, err = e.filterDevboxLifetime(ctx, tx, hosts, r.Account, r.WorkflowID, e.Now()); err != nil {
			return r, err
		}
	}
	if len(hosts) > 0 {
		if err := lockQueues(ctx, tx, hosts...); err != nil { // held already (lockReleaseQueues): re-entrant
			return r, err
		}
		capable, err := capableHosts(ctx, tx, hosts, runModelNeeds(r))
		if err != nil {
			return r, err
		}
		if len(capable) > 0 {
			hosts = capable
		}
		rk, err := runQueueRankTx(ctx, tx, r.ID)
		if err != nil {
			return r, err
		}
		if target, err = e.firstWithRoom(ctx, tx, preferring(hosts, r.Host), runModelNeeds(r), r.Account, r.ID, r.WorkflowID, repos[0], true, r.Priority, rk.Tier); err != nil {
			return r, err
		}
		if target == "" {
			target = preferring(hosts, r.Host)[0]
		}
	} else {
		reporting, err := reportingHosts(ctx, tx, r.Account, repos)
		if err == nil {
			reporting, err = allowedHosts(ctx, tx, reporting, r.work(repos))
		}
		if err == nil {
			reporting, err = e.withoutUnreadyBoxes(ctx, tx, reporting)
		}
		if err != nil || len(reporting) == 0 || slices.Contains(reporting, r.Host) {
			return r, err
		}
		target = reporting[0]
		if err := lockQueue(ctx, tx, target); err != nil {
			return r, err
		}
	}
	if target == r.Host {
		return r, nil
	}
	if err := e.moveRunHost(ctx, tx, r, target, "auto",
		fmt.Sprintf("host auto, released from its dependencies: %s reports %s", target, strings.Join(repoDirs(repos), " and "))); err != nil {
		return r, err
	}
	return scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID))
}

// eligibleHosts are w's account's hosts, by name, that can take a placed run now: connected (a stream
// seen in the last minute, as host_status.online), not draining or away (hostAway), with every
// project w works in (repo_places.go), no laptop but w's own, and no burst devbox unless w may go to
// one (devbox_logins.go). Every path that places or moves a run by itself chooses among these.
func (e *Engine) eligibleHosts(ctx context.Context, tx pgx.Tx, w devboxWork) ([]string, error) {
	var places repoPlaces
	if len(w.repos) > 0 {
		var err error
		if places, err = loadRepoPlaces(ctx, tx, w.account); err != nil {
			return nil, err
		}
	}
	return e.availableHosts(ctx, tx, w, func(h string) bool { return places.has(h, w.repos) })
}

// availableHosts are eligibleHosts, with the hosts that have w's projects chosen by has.
func (e *Engine) availableHosts(ctx context.Context, tx pgx.Tx, w devboxWork, has func(host string) bool) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT k.host FROM host_keys k JOIN hosts h ON h.name = k.host
		WHERE k.account_id = $1 AND h.stream_id IS NOT NULL AND h.last_seen > $2
		ORDER BY k.host`, w.account, e.Now().Add(-time.Minute))
	if err != nil {
		return nil, err
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := hosts[:0]
	for _, h := range hosts {
		if !has(h) {
			continue
		}
		away, err := e.hostAway(ctx, tx, h)
		if err != nil {
			return nil, err
		}
		if away == "" {
			out = append(out, h)
		}
	}
	return allowedHosts(ctx, tx, out, w)
}

// withoutUnreadyBoxes are hosts less the burst devboxes still being set up, which take no work yet
// (as hostAway says of a connected one).
func (e *Engine) withoutUnreadyBoxes(ctx context.Context, tx pgx.Tx, hosts []string) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT h.name FROM hosts h WHERE h.name = ANY($1::text[]) AND host_availability(h, $2) <> 'provisioning' ORDER BY h.name", hosts, e.Now())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func noEligibleHost(repos []repoRef) error {
	if len(repos) == 0 {
		return bad("host auto: no host of this account's that can take this run is connected and available now (a computer that comes and goes is used only when named, and a burst devbox takes only the work devbox_allowed_work lists)")
	}
	return bad("host auto: no connected, available host of this account's that can take this run reports %s (host_repositories lists them; a computer that comes and goes is used only when named, and a burst devbox takes only the work devbox_allowed_work lists)", strings.Join(repoDirs(repos), " and "))
}

// lockQueues takes every host's queue lock in name order, so two transactions taking several
// cannot deadlock on each other.
func lockQueues(ctx context.Context, tx pgx.Tx, hosts ...string) error {
	sorted := slices.Clone(hosts)
	slices.Sort(sorted)
	for _, h := range slices.Compact(sorted) {
		if err := lockQueue(ctx, tx, h); err != nil {
			return err
		}
	}
	return nil
}

// preferring orders hosts with first (when among them) ahead of the rest, which keep their order.
func preferring(hosts []string, first string) []string {
	out := make([]string, 0, len(hosts))
	if slices.Contains(hosts, first) {
		out = append(out, first)
	}
	for _, h := range hosts {
		if h != first {
			out = append(out, h)
		}
	}
	return out
}

// firstWithRoom is the first of hosts that can run needs (catalogReason) and whose own admission
// check (room, or for an immediate run only its hard guardrails) admits the run (candidateID: "" for
// one not made yet) in its own folder for ref, or "". Call it holding every host's queue lock.
func (e *Engine) firstWithRoom(ctx context.Context, tx pgx.Tx, hosts []string, needs []modelNeed, account int64, candidateID, workflowID string, ref repoRef, selected bool, priority string, candidateTier int) (string, error) {
	var places repoPlaces
	for _, h := range hosts {
		if why, err := catalogReason(ctx, tx, h, needs); err != nil || why != "" {
			if err != nil {
				return "", err
			}
			continue
		}
		repo := ref.dir
		if repo != "" && h != ref.host {
			if places == nil {
				var err error
				if places, err = loadRepoPlaces(ctx, tx, account); err != nil {
					return "", err
				}
			}
			repo, _ = places.on(h, ref)
		}
		est, err := repositoryMemory(ctx, tx, account, h, workflowID, repo, selected)
		if err != nil {
			return "", err
		}
		var why string
		if priority == PriorityImmediate {
			why, err = e.roomImmediate(ctx, tx, h, candidateID, workflowID, repo, est)
		} else {
			why, _, err = e.roomDecision(ctx, tx, h, candidateID, workflowID, repo, est, candidateTier)
		}
		if err != nil {
			return "", err
		}
		if why == "" {
			return h, nil
		}
	}
	return "", nil
}

// placeNewRun chooses the host for a new run of d (workflow's own host defHost) for host auto: the
// first eligible host with room, the workflow's own first; with none, the workflow's own when it is
// eligible, else the first eligible, where the run queues until one has room. It holds every
// eligible host's queue lock. With deps, the run waits for them, not for room: it is only placed.
func (e *Engine) placeNewRun(ctx context.Context, tx pgx.Tx, account int64, d Definition, workflowID, input, explicitRepo, priority string, candidateTier int, deps bool) (string, error) {
	required, optional, err := placementRepos(d, input, explicitRepo)
	if err != nil {
		return "", err
	}
	repos := required
	if optional != "" {
		repos = []repoRef{{d.Host, optional}}
	}
	hosts, err := e.eligibleHosts(ctx, tx, newWork(ctx, account, workflowID, d.Host, repos))
	if err != nil {
		return "", err
	}
	if len(hosts) == 0 && optional != "" { // no host has the named repository: the finder picks one
		repos = nil
		if hosts, err = e.eligibleHosts(ctx, tx, newWork(ctx, account, workflowID, d.Host, nil)); err != nil {
			return "", err
		}
	}
	if len(hosts) > 0 {
		if hosts, err = e.filterDevboxLifetime(ctx, tx, hosts, account, workflowID, e.Now()); err != nil {
			return "", err
		}
	}
	if len(hosts) == 0 {
		if deps {
			return d.Host, nil // an upstream run may yet set the repository up: placeReleasedAuto places it when released
		}
		return "", noEligibleHost(repos)
	}
	// Only a host that can run the plan's models; with none, the run queues on one of the others,
	// saying which provider is missing, until one can.
	needs := d.modelNeeds(account, d.Project.Mode == ProjectMatch && explicitRepo == "")
	capable, err := capableHosts(ctx, tx, hosts, needs)
	if err != nil {
		return "", err
	}
	if len(capable) > 0 {
		hosts = capable
	}
	hosts = preferring(hosts, d.Host)
	if deps {
		return hosts[0], nil
	}
	if err := lockQueues(ctx, tx, hosts...); err != nil {
		return "", err
	}
	var repo repoRef
	if len(repos) > 0 {
		repo = repos[0]
	}
	h, err := e.firstWithRoom(ctx, tx, hosts, needs, account, "", workflowID, repo, len(repos) > 0, priority, candidateTier)
	if err != nil || h != "" {
		return h, err
	}
	return hosts[0], nil
}

// movableReason says why queued run id cannot change host ("" when it can): only a run that has
// not started can move (queued or waiting on dependencies, never launched, with no workspace, no
// retry pending and not answered back into the queue). It locks the run's row.
func movableReason(ctx context.Context, tx pgx.Tx, id string) (string, error) {
	var status, workspace string
	var launched, retry, resumed bool
	err := tx.QueryRow(ctx, `SELECT status, workspace_id, launched_at IS NOT NULL, start_retry_queued OR start_retry_at IS NOT NULL,
		resume_queued_at IS NOT NULL FROM workflow_runs WHERE id = $1 FOR UPDATE`, id).Scan(&status, &workspace, &launched, &retry, &resumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if (status != Queued && status != WaitingDependency) || launched || retry || resumed || workspace != "" {
		return fmt.Sprintf("only a run that has not started can move to another host; this one is %s and has started on its host",
			strings.ReplaceAll(status, "_", " ")), nil
	}
	return "", nil
}

// moveRunHost changes queued run r's host to to, in place: its queue place on r.Host is released
// in the caller's transaction (which holds both hosts' queue locks and r's row), and it joins to's
// queue in the place its age gives it, to work in to's own folder for its project (repo_places.go).
// kind is move, auto, replace, burst or home. A move by hand names to for good; a run taken off the
// burst devbox it was named for is on a host nobody chose (host_named NULL). A person's acceptance of
// a burst devbox (burst_accepted_at) ends with the move. A host that lacks its project is refused.
func (e *Engine) moveRunHost(ctx context.Context, tx pgx.Tx, r run, to, kind, reason string) error {
	repo, requested, lacks, err := r.reposOn(ctx, tx, to)
	if err != nil {
		return err
	}
	if lacks != "" {
		return conflict("not moved from %s to %s: %s", r.Host, to, lacks)
	}
	est, err := repositoryMemory(ctx, tx, r.Account, to, r.WorkflowID, repo, r.ProjectSelected)
	if err != nil {
		return err
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET host = $2, host_chosen = $3, estimated_memory_bytes = $4, moved_at = $5,
		host_moves = host_moves + 1, replaced_at = CASE WHEN $6 THEN $5 ELSE replaced_at END, queue_reason = '', updated_at = $5,
		estimated_memory_source = $7, burst_accepted_at = NULL, repo = $8, requested_repo = $9,
		host_named = CASE WHEN $10 = 'move' THEN true WHEN $10 = 'home' AND host_named THEN NULL ELSE host_named END
		WHERE id = $1`, r.ID, to, to != r.Def.Host, est.Bytes, now, kind == "replace", est.Source, repo, requested, kind); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, r.ID, r.Account, now, r.Host, to, kind, reason); err != nil {
		return err
	}
	e.logAdmission(to, r.ID, "move", fmt.Sprintf("%s from %s: %s", kind, r.Host, reason), "none")
	where := ""
	if repo != r.Repo {
		where = fmt.Sprintf(" (%s is in %s there)", r.Repo, repo)
	}
	return e.event(ctx, tx, r, "moved", nil, nil, fmt.Sprintf("moved from %s to %s: %s%s", r.Host, to, reason, where))
}

// repoRefs are r's repository and the one it asked for, those it has.
func (r run) repoRefs() (refs []repoRef) {
	for _, dir := range []string{r.Repo, r.RequestedRepo} {
		if ref := (repoRef{r.Host, dir}); dir != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs
}

// reposOn are r's repository and the one it asked for as host to names them: to's own folders for
// them. lacks says why to has no folder for one of them: r may not go there, as its path there can be
// another repository's.
func (r run) reposOn(ctx context.Context, q repoQuerier, to string) (repo, requested, lacks string, _ error) {
	places, err := loadRepoPlaces(ctx, q, r.Account)
	if err != nil {
		return "", "", "", err
	}
	if lacks = places.lacks(to, r.repoRefs()); lacks != "" {
		return "", "", lacks, nil
	}
	repo, _ = places.on(to, repoRef{r.Host, r.Repo})
	requested, _ = places.on(to, repoRef{r.Host, r.RequestedRepo})
	return repo, requested, "", nil
}

// MoveRunHost moves account's queued run to host to ("auto": to whichever eligible host has room,
// and from then on wherever the queue finds room; a burst devbox by name only WithDevboxAccepted),
// in place: the same run, the same approval, its place on its old host's queue released in the same
// transaction. A run that has started is never moved. It returns what happened, in words.
func (e *Engine) MoveRunHost(ctx context.Context, account int64, runID, to string) (string, error) {
	to = strings.TrimSpace(to)
	if !uuidRe.MatchString(runID) {
		return "", ErrNotFound
	}
	if to == "" {
		return "", bad("move needs a host: one of this account's, or auto")
	}
	if to != HostAuto && !hostclient.ValidName(to) {
		return "", bad("%q is not a host's name", to)
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	var msg string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2", runID, account))
		if err != nil {
			return err
		}
		if r.Runtime == RuntimeContainer {
			return conflict("a V2 run waits in its pool and runs on the container host the pool scheduler places it on: it cannot be moved to a host by hand")
		}
		if r.Status != Queued && r.Status != WaitingDependency || r.WorkspaceID != "" {
			// Said first, before the target's checks; re-checked below under the locks.
			return conflict("only a run that has not started can move to another host; this one is %s and has started on its host",
				strings.ReplaceAll(r.Status, "_", " "))
		}
		repos, err := runPlacementRepos(ctx, tx, r)
		if err != nil {
			return err
		}
		var hosts []string
		var toBox bool
		if to == HostAuto {
			if hosts, err = e.eligibleHosts(ctx, tx, r.work(repos)); err != nil {
				return err
			}
			if hosts, err = e.filterDevboxLifetime(ctx, tx, hosts, account, r.WorkflowID, e.Now()); err != nil {
				return err
			}
		} else {
			if err := ownsHost(ctx, tx, account, to); err != nil {
				return err
			}
			if toBox, err = IsDevbox(ctx, tx, to); err != nil {
				return err
			}
			if toBox {
				var barred string
				if err := tx.QueryRow(ctx, "SELECT burst_barred FROM workflow_runs WHERE id = $1", r.ID).Scan(&barred); err != nil {
					return err
				}
				if barred == "landing" {
					return conflict("this run left a burst devbox to land: landing and deploying run on a permanent host")
				}
				if barred == "returned" {
					return conflict("this run already came back from a burst devbox, where a login it needs was missing: it stays on a permanent host")
				}
				if !devboxAccepted(ctx) {
					return unwarned(to)
				}
			}
			for _, repo := range repos {
				_, has, err := repoOn(ctx, tx, r.Account, to, repo)
				if err != nil {
					return err
				}
				if !has {
					hint, err := ReportedReposHint(ctx, tx, to, repo.dir)
					if err != nil {
						return err
					}
					return bad("host %s has not reported the repository %s, which this run works in%s", to, repo.dir, hint)
				}
			}
			hosts = []string{to}
		}
		// Queue locks before the run's row, as everywhere else; several, in name order.
		if err := lockQueues(ctx, tx, append([]string{r.Host}, hosts...)...); err != nil {
			return err
		}
		if why, err := movableReason(ctx, tx, r.ID); err != nil || why != "" {
			if err != nil {
				return err
			}
			return conflict("%s", why)
		}
		if r, err = scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID)); err != nil {
			return err
		}
		if r.Host == to {
			if !r.HostAuto && !r.unpinned() {
				return conflict("this run is already on %s", to)
			}
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET host_auto = false, host_named = true, updated_at = $2,
				burst_accepted_at = CASE WHEN $3 THEN $2 ELSE burst_accepted_at END WHERE id = $1`, r.ID, e.Now(), toBox); err != nil {
				return err
			}
			msg = fmt.Sprintf("kept on %s, which it no longer leaves for another host", to)
			return e.event(ctx, tx, r, "moved", nil, nil, msg)
		}
		if to != HostAuto {
			if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET host_auto = false WHERE id = $1", r.ID); err != nil {
				return err
			}
			msg = fmt.Sprintf("moved from %s to %s", r.Host, to)
			if err := e.moveRunHost(ctx, tx, r, to, "move", "moved by "+moverWords(ctx)); err != nil || !toBox {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE workflow_runs SET burst_accepted_at = $2 WHERE id = $1", r.ID, e.Now())
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET host_auto = true, host_named = false, updated_at = $2 WHERE id = $1", r.ID, e.Now()); err != nil {
			return err
		}
		if r.Status == WaitingDependency {
			// Placed for good when its dependencies are done (placeReleasedAuto); meanwhile on a
			// connected host with its repository, when its own is not one.
			if len(hosts) > 0 && !slices.Contains(hosts, r.Host) {
				msg = fmt.Sprintf("set to host auto and moved from %s to %s, which has its repository; it is placed again when its dependencies are done", r.Host, hosts[0])
				return e.moveRunHost(ctx, tx, r, hosts[0], "auto", "host auto, set by "+moverWords(ctx)+": "+hosts[0]+" has its repository")
			}
			msg = fmt.Sprintf("set to host auto: it waits on its dependencies on %s, and is placed on a host with its repository when they are done", r.Host)
			return e.event(ctx, tx, r, "moved", nil, nil, msg)
		}
		// Stay where there is room; else go to the first other eligible host with room.
		rk, err := runQueueRankTx(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		h, err := e.firstWithRoom(ctx, tx, preferring(hosts, r.Host), runModelNeeds(r), account, r.ID, r.WorkflowID, repoRef{r.Host, r.Repo}, r.ProjectSelected, r.Priority, rk.Tier)
		if err != nil {
			return err
		}
		if h == "" || h == r.Host {
			msg = fmt.Sprintf("set to host auto: it waits on %s and moves to the first host with its repository that has room", r.Host)
			return e.event(ctx, tx, r, "moved", nil, nil, msg)
		}
		msg = fmt.Sprintf("set to host auto and moved from %s to %s, which has room", r.Host, h)
		return e.moveRunHost(ctx, tx, r, h, "auto", "host auto, set by "+moverWords(ctx)+": "+h+" has room")
	})
	if err != nil {
		return "", err
	}
	flushPushes()
	return msg, nil
}

// moverWords says who moved a run: an API key, or Zach.
func moverWords(ctx context.Context) string {
	if a := apiActorFrom(ctx); a.KeyID != "" {
		return fmt.Sprintf("API key %q", a.KeyName)
	}
	return "hand"
}

// replaceQueued re-places queued runs that have not started on another eligible host with room:
// runs for host auto, and runs whose maker named no host (mayOverflowSQL), whenever theirs has none;
// and runs on a non-ephemeral host onto any ready ephemeral burst host that they may use
// (devbox_logins.go), has the repository and has room. A run on a host someone named stays there. One
// whose maker is unknown (host_named NULL) is moved once, after waiting there longer than
// Limits.ReplaceAfter. Running runs are never moved.
func (e *Engine) replaceQueued(ctx context.Context) error {
	ctx = withCandidateMemo(ctx)
	wait := e.Limits.ReplaceAfter
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r
		JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		LEFT JOIN workflow_schedules ws ON ws.id = r.schedule_id
		WHERE r.status = $1 AND `+unbegunSQL+`
		  AND (
			r.host_auto
			OR `+mayOverflowSQL+`
			OR r.host_named IS NOT TRUE AND ($2::bigint > 0 AND r.replaced_at IS NULL AND coalesce(r.moved_at, r.created_at) <= $3)
			OR r.host_named IS NOT TRUE AND (
				EXISTS (
					SELECT 1 FROM devbox_instances d
					JOIN hosts dh ON dh.name = d.host_name
					WHERE d.account_id = r.account_id AND d.state = 'ready'
					  AND dh.ephemeral AND NOT dh.draining
					  AND dh.stream_id IS NOT NULL AND dh.last_seen > $4
				)
				AND NOT EXISTS (SELECT 1 FROM hosts rh WHERE rh.name = r.host AND rh.ephemeral)
			)
		  )
		ORDER BY `+queueTierSQL+`, coalesce(r.resume_queued_at, r.created_at), r.id LIMIT 200`, Queued, int64(wait), now.Add(-wait), now.Add(-time.Minute))
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		txCtx, flushPushes := e.CollectPushes(ctx)
		if err := pgx.BeginFunc(txCtx, e.p, func(tx pgx.Tx) error { return e.replaceOne(txCtx, tx, id) }); err != nil {
			errs = append(errs, err)
			continue
		}
		flushPushes()
	}
	return errors.Join(errs...)
}

// unpinned says that nobody named r's host: the queue may take r to another as soon as its own has
// no room.
func (r run) unpinned() bool { return r.HostNamed != nil && !*r.HostNamed }

// pinned says that someone named r's host, or may have: a run made before host_named was recorded
// counts when it is on another host than its workflow's.
func (r run) pinned() bool {
	if r.HostNamed != nil {
		return *r.HostNamed
	}
	return r.HostChosen && !r.HostAuto
}

// mayOverflowSQL is a queued run r that may leave its full host at once: nobody named it, and it has
// done no work yet. A run sent home from a burst devbox has (its branch and step came with it, and
// its own host may have the login it missed), so it waits there as it always has.
const mayOverflowSQL = `(r.host_named IS FALSE AND r.step = 0 AND r.burst_barred <> 'returned'
	AND NOT EXISTS (SELECT 1 FROM workflow_run_host_moves hm WHERE hm.run_id = r.id AND hm.kind = 'reschedule'))`

// unbegunSQL is a queued run r the queue may still move: nothing of it was ever sent to its host.
const unbegunSQL = `(r.runtime = 'paseo' AND NOT r.start_retry_queued AND r.start_retry_at IS NULL AND r.launched_at IS NULL
	AND r.resume_queued_at IS NULL AND r.workspace_id = '' AND (NOT r.started_by_hand OR r.host_auto))`

// keptByUnclearProject says, for a run r that waits on its host and that the queue may move at once,
// which other hosts cannot take it only because it is not clear which of several folders is its
// project (repoPlaces.unclear), or "". They are the hosts replaceOne would choose among otherwise.
// places are r's account's.
func (e *Engine) keptByUnclearProject(ctx context.Context, tx pgx.Tx, r run, places repoPlaces) (string, error) {
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return "", err
	}
	why := map[string]string{}
	for host := range places {
		if reason := places.unclear(host, repos); host != r.Host && reason != "" {
			why[host] = reason
		}
	}
	if len(why) == 0 {
		return "", nil
	}
	var movable bool
	if err := tx.QueryRow(ctx, "SELECT "+unbegunSQL+" AND (r.host_auto OR "+mayOverflowSQL+") FROM workflow_runs r WHERE r.id = $1", r.ID).Scan(&movable); err != nil || !movable {
		return "", err
	}
	hosts, err := e.availableHosts(ctx, tx, r.work(repos), func(h string) bool { return why[h] != "" })
	if err != nil {
		return "", err
	}
	if hosts, err = capableHosts(ctx, tx, hosts, runModelNeeds(r)); err != nil {
		return "", err
	}
	if hosts, err = e.filterDevboxLifetime(ctx, tx, hosts, r.Account, r.WorkflowID, e.Now()); err != nil {
		return "", err
	}
	reasons := make([]string, len(hosts))
	for i, h := range hosts {
		reasons[i] = why[h]
	}
	return strings.Join(reasons, "; "), nil
}

func (e *Engine) readyBurstHosts(ctx context.Context, tx pgx.Tx, account int64, workflowID string, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT d.host_name FROM devbox_instances d
		JOIN hosts h ON h.name = d.host_name
		WHERE d.account_id = $1 AND d.state = 'ready' AND h.ephemeral AND NOT h.draining
		  AND d.host_name = ANY($2::text[])
		ORDER BY d.hard_expires_at DESC, d.created_at DESC, d.host_name`, account, candidates)
	if err != nil {
		return nil, err
	}
	ready, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	return e.filterDevboxLifetime(ctx, tx, ready, account, workflowID, e.Now())
}

func (e *Engine) replaceOne(ctx context.Context, tx pgx.Tx, id string) error {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return err
	}
	hosts, err := e.eligibleHosts(ctx, tx, r.work(repos))
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return h == r.Host })
	needs := runModelNeeds(r)
	if others, err = capableHosts(ctx, tx, others, needs); err != nil || len(others) == 0 {
		return err
	}
	if others, err = e.filterDevboxLifetime(ctx, tx, others, r.Account, r.WorkflowID, e.Now()); err != nil || len(others) == 0 {
		return err
	}
	if err := lockQueues(ctx, tx, append([]string{r.Host}, others...)...); err != nil {
		return err
	}
	if why, err := movableReason(ctx, tx, r.ID); err != nil || why != "" {
		return err
	}
	locked, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID))
	if err != nil {
		return err
	}
	if locked.Host != r.Host || locked.Status != Queued {
		return nil // moved or released meanwhile: the next pass looks again
	}
	r = locked
	// A run started by hand (host auto, back in the queue after its host refused its provider)
	// skips the queue's load: it needs only a host's hard guardrails, as an immediate run does.
	priority := r.Priority
	if r.StartedByHand {
		priority = PriorityImmediate
	}
	var replaced, overflows bool
	var queuedAt time.Time
	if err := tx.QueryRow(ctx, "SELECT r.replaced_at IS NOT NULL, coalesce(r.moved_at, r.created_at), "+mayOverflowSQL+" FROM workflow_runs r WHERE r.id = $1", r.ID).Scan(&replaced, &queuedAt, &overflows); err != nil {
		return err
	}
	if !r.HostAuto && r.HostNamed != nil && *r.HostNamed {
		return nil // named meanwhile
	}
	var hostEphemeral bool
	if err := tx.QueryRow(ctx, "SELECT coalesce((SELECT ephemeral FROM hosts WHERE name = $1), false)", r.Host).Scan(&hostEphemeral); err != nil {
		return err
	}
	rk, err := runQueueRankTx(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	repo := repoRef{r.Host, r.Repo}
	// A run its own host has room for stays: the queue starts it there.
	if h, err := e.firstWithRoom(ctx, tx, []string{r.Host}, needs, r.Account, r.ID, r.WorkflowID, repo, r.ProjectSelected, priority, rk.Tier); err != nil || h != "" {
		return err
	}
	if r.HostAuto {
		h, err := e.firstWithRoom(ctx, tx, others, needs, r.Account, r.ID, r.WorkflowID, repo, r.ProjectSelected, priority, rk.Tier)
		if err != nil || h == "" {
			return err
		}
		return e.moveRunHost(ctx, tx, r, h, "auto", fmt.Sprintf("host auto: %s has no room, %s has", r.Host, h))
	}
	// Re-home unlaunched queued runs from primary hosts immediately onto any ready burst devbox
	// that reports the required repository, has room, and has enough remaining lifetime.
	if !hostEphemeral {
		burstOthers, err := e.readyBurstHosts(ctx, tx, r.Account, r.WorkflowID, others)
		if err != nil {
			return err
		}
		if len(burstOthers) > 0 {
			h, err := e.firstWithRoom(ctx, tx, burstOthers, needs, r.Account, r.ID, r.WorkflowID, repo, r.ProjectSelected, priority, rk.Tier)
			if err != nil {
				return err
			}
			if h != "" {
				return e.moveRunHost(ctx, tx, r, h, "burst", fmt.Sprintf("re-homed from %s to ready devbox %s", r.Host, h))
			}
		}
	}
	if overflows {
		h, err := e.firstWithRoom(ctx, tx, others, needs, r.Account, r.ID, r.WorkflowID, repo, r.ProjectSelected, priority, rk.Tier)
		if err != nil || h == "" {
			return err
		}
		return e.moveRunHost(ctx, tx, r, h, "auto", fmt.Sprintf("nobody named a host for it: %s has no room, %s has", r.Host, h))
	}
	if replaced || e.Limits.ReplaceAfter <= 0 || e.Now().Before(queuedAt.Add(e.Limits.ReplaceAfter)) {
		return nil
	}
	h, err := e.firstWithRoom(ctx, tx, others, needs, r.Account, r.ID, r.WorkflowID, repo, r.ProjectSelected, priority, rk.Tier)
	if err != nil || h == "" {
		return err
	}
	return e.moveRunHost(ctx, tx, r, h, "replace", fmt.Sprintf("queued on %s for longer than %.0f minutes; %s has room", r.Host, e.Limits.ReplaceAfter.Minutes(), h))
}
