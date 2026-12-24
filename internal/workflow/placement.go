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
// project with none needs no repository: its finder picks one of the host's.
func placementRepos(d Definition, input, explicitRepo string) (required []string, optional string, err error) {
	switch d.Project.Mode {
	case ProjectFixed:
		return []string{d.Project.Directory}, "", nil
	case ProjectMatch:
		if explicitRepo != "" {
			return []string{explicitRepo}, "", nil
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
		return []string{route.Directory}, "", nil
	}
	return nil, "", nil
}

// runPlacementRepos are the directories a host must report to take run r, which has not started:
// a fixed project's directory, the repository it asked for (requested_repo, even before its project
// is selected), its selected repository, and a mapped workflow's tree source. A run still waiting on
// dependencies also needs what its release will check (requestedRepoForRunTx, or a mapped route).
func runPlacementRepos(ctx context.Context, tx pgx.Tx, r run) ([]string, error) {
	var repos []string
	add := func(dir string) {
		if dir = strings.TrimSpace(dir); dir != "" && !slices.Contains(repos, dir) {
			repos = append(repos, dir)
		}
	}
	d := r.Def.normalized()
	if d.Project.Mode == ProjectFixed {
		add(d.Project.Directory)
	}
	add(r.RequestedRepo)
	if r.ProjectSelected {
		add(r.Repo)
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
			add(repo)
		case ProjectMap:
			if d.Project.TreeSource == nil {
				if route, err := ResolveProjectRoute(d.Project.Routes, nil, r.Input, "", ""); err == nil {
					add(route.Directory)
				}
			}
		}
	}
	if d.Project.Mode == ProjectMap && d.Project.TreeSource != nil {
		add(d.Project.TreeSource.Directory)
	}
	return repos, nil
}

// reportingHosts are account's hosts, by name, that report every one of repos, connected or not.
func reportingHosts(ctx context.Context, tx pgx.Tx, account int64, repos []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT k.host FROM host_keys k
		WHERE k.account_id = $1 AND NOT EXISTS (SELECT 1 FROM unnest($2::text[]) want(dir)
			WHERE NOT EXISTS (SELECT 1 FROM host_repositories hr WHERE hr.host = k.host AND hr.directory = want.dir))
		ORDER BY k.host`, account, repos)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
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
				home, err := resolveHomeHost(ctx, tx, r)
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
		fmt.Sprintf("host auto, released from its dependencies: %s reports %s", target, strings.Join(repos, " and "))); err != nil {
		return r, err
	}
	return scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID))
}

// eligibleHosts are w's account's hosts, by name, that can take a placed run now: connected (a stream
// seen in the last minute, as host_status.online), not draining or away (hostAway), reporting every
// directory w works in, and no burst devbox unless w may go to one (devbox_logins.go). Every path
// that places or moves a run by itself chooses among these.
func (e *Engine) eligibleHosts(ctx context.Context, tx pgx.Tx, w devboxWork) ([]string, error) {
	repos := w.dirs
	if repos == nil {
		repos = []string{}
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT k.host FROM host_keys k JOIN hosts h ON h.name = k.host
		WHERE k.account_id = $1 AND h.stream_id IS NOT NULL AND h.last_seen > $2
		  AND NOT EXISTS (SELECT 1 FROM unnest($3::text[]) want(dir)
			WHERE NOT EXISTS (SELECT 1 FROM host_repositories hr WHERE hr.host = k.host AND hr.directory = want.dir))
		ORDER BY k.host`, w.account, e.Now().Add(-time.Minute), repos)
	if err != nil {
		return nil, err
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := hosts[:0]
	for _, h := range hosts {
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

func noEligibleHost(repos []string) error {
	if len(repos) == 0 {
		return bad("host auto: no host of this account's that can take this run is connected and available now (a burst devbox takes only the work devbox_allowed_work lists)")
	}
	return bad("host auto: no connected, available host of this account's that can take this run reports %s (host_repositories lists them; a burst devbox takes only the work devbox_allowed_work lists)", strings.Join(repos, " and "))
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
// check (room, or for an immediate run only its hard guardrails) admits the run (candidateID: "" for one not made yet), or "". Call it
// holding every host's queue lock.
func (e *Engine) firstWithRoom(ctx context.Context, tx pgx.Tx, hosts []string, needs []modelNeed, account int64, candidateID, workflowID, repo string, selected bool, priority string, candidateTier int) (string, error) {
	for _, h := range hosts {
		if why, err := catalogReason(ctx, tx, h, needs); err != nil || why != "" {
			if err != nil {
				return "", err
			}
			continue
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
		repos = []string{optional}
	}
	hosts, err := e.eligibleHosts(ctx, tx, newWork(ctx, account, workflowID, repos))
	if err != nil {
		return "", err
	}
	if len(hosts) == 0 && optional != "" { // no host has the named repository: the finder picks one
		repos = nil
		if hosts, err = e.eligibleHosts(ctx, tx, newWork(ctx, account, workflowID, nil)); err != nil {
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
	needs := d.modelNeeds(d.Project.Mode == ProjectMatch && explicitRepo == "")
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
	repo := ""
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
// queue in the place its age gives it. kind is move, auto, replace, burst or home. A person's
// acceptance of a burst devbox (burst_accepted_at) ends with the move.
func (e *Engine) moveRunHost(ctx context.Context, tx pgx.Tx, r run, to, kind, reason string) error {
	est, err := repositoryMemory(ctx, tx, r.Account, to, r.WorkflowID, r.Repo, r.ProjectSelected)
	if err != nil {
		return err
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET host = $2, host_chosen = $3, estimated_memory_bytes = $4, moved_at = $5,
		host_moves = host_moves + 1, replaced_at = CASE WHEN $6 THEN $5 ELSE replaced_at END, queue_reason = '', updated_at = $5,
		estimated_memory_source = $7, burst_accepted_at = NULL
		WHERE id = $1`, r.ID, to, to != r.Def.Host, est.Bytes, now, kind == "replace", est.Source); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, r.ID, r.Account, now, r.Host, to, kind, reason); err != nil {
		return err
	}
	e.logAdmission(to, r.ID, "move", fmt.Sprintf("%s from %s: %s", kind, r.Host, reason), "none")
	return e.event(ctx, tx, r, "moved", nil, nil, fmt.Sprintf("moved from %s to %s: %s", r.Host, to, reason))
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
				var returned bool
				if err := tx.QueryRow(ctx, "SELECT burst_barred = 'returned' FROM workflow_runs WHERE id = $1", r.ID).Scan(&returned); err != nil {
					return err
				}
				if returned {
					return conflict("this run already came back from a burst devbox, where a login it needs was missing: it stays on a permanent host")
				}
				if !devboxAccepted(ctx) {
					return unwarned(to)
				}
			}
			for _, repo := range repos {
				has, err := repoReported(ctx, tx, to, repo)
				if err != nil {
					return err
				}
				if !has {
					hint, err := ReportedReposHint(ctx, tx, to, repo)
					if err != nil {
						return err
					}
					return bad("host %s has not reported the repository %s, which this run works in%s", to, repo, hint)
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
			if !r.HostAuto {
				return conflict("this run is already on %s", to)
			}
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET host_auto = false, updated_at = $2,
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
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET host_auto = true, updated_at = $2 WHERE id = $1", r.ID, e.Now()); err != nil {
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
		h, err := e.firstWithRoom(ctx, tx, preferring(hosts, r.Host), runModelNeeds(r), account, r.ID, r.WorkflowID, r.Repo, r.ProjectSelected, r.Priority, rk.Tier)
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
// runs for host auto whenever theirs has none, runs on a non-ephemeral host immediately onto any
// ready ephemeral burst host that they may use (devbox_logins.go), reports the repository and has
// room, and runs on a named host once, after waiting there longer than Limits.ReplaceAfter. Running
// runs are never moved.
func (e *Engine) replaceQueued(ctx context.Context) error {
	wait := e.Limits.ReplaceAfter
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r
		JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		LEFT JOIN workflow_schedules ws ON ws.id = r.schedule_id
		WHERE r.status = $1 AND r.runtime = 'paseo' AND NOT r.start_retry_queued AND r.start_retry_at IS NULL AND r.launched_at IS NULL
		  AND r.resume_queued_at IS NULL AND r.workspace_id = '' AND (NOT r.started_by_hand OR r.host_auto)
		  AND (
			r.host_auto
			OR ($2::bigint > 0 AND r.replaced_at IS NULL AND coalesce(r.moved_at, r.created_at) <= $3)
			OR (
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
	var replaced bool
	var queuedAt time.Time
	if err := tx.QueryRow(ctx, "SELECT replaced_at IS NOT NULL, coalesce(moved_at, created_at) FROM workflow_runs WHERE id = $1", r.ID).Scan(&replaced, &queuedAt); err != nil {
		return err
	}
	var hostEphemeral bool
	if err := tx.QueryRow(ctx, "SELECT coalesce((SELECT ephemeral FROM hosts WHERE name = $1), false)", r.Host).Scan(&hostEphemeral); err != nil {
		return err
	}
	rk, err := runQueueRankTx(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	// A run its own host has room for stays: the queue starts it there.
	if h, err := e.firstWithRoom(ctx, tx, []string{r.Host}, needs, r.Account, r.ID, r.WorkflowID, r.Repo, r.ProjectSelected, priority, rk.Tier); err != nil || h != "" {
		return err
	}
	if r.HostAuto {
		h, err := e.firstWithRoom(ctx, tx, others, needs, r.Account, r.ID, r.WorkflowID, r.Repo, r.ProjectSelected, priority, rk.Tier)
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
			h, err := e.firstWithRoom(ctx, tx, burstOthers, needs, r.Account, r.ID, r.WorkflowID, r.Repo, r.ProjectSelected, priority, rk.Tier)
			if err != nil {
				return err
			}
			if h != "" {
				return e.moveRunHost(ctx, tx, r, h, "burst", fmt.Sprintf("re-homed from %s to ready devbox %s", r.Host, h))
			}
		}
	}
	if replaced || e.Limits.ReplaceAfter <= 0 || e.Now().Before(queuedAt.Add(e.Limits.ReplaceAfter)) {
		return nil
	}
	h, err := e.firstWithRoom(ctx, tx, others, needs, r.Account, r.ID, r.WorkflowID, r.Repo, r.ProjectSelected, priority, rk.Tier)
	if err != nil || h == "" {
		return err
	}
	return e.moveRunHost(ctx, tx, r, h, "replace", fmt.Sprintf("queued on %s for longer than %.0f minutes; %s has room", r.Host, e.Limits.ReplaceAfter.Minutes(), h))
}
