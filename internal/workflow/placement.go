package workflow

import (
	"cmp"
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
// project with none names no repository: its finder picks one of the host's (eligibleHosts). Each is
// as d's host names it (repo_places.go).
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
// host's, and for a run nobody named a host for, those of every host of the account's that reports its
// repository, or with none yet of every host (placeReleased may move it to one), all in name order.
func (e *Engine) lockReleaseQueues(ctx context.Context, tx pgx.Tx, id, host string) error {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
	if err == nil && r.Runtime == RuntimeContainer {
		return nil // a V2 run waits in its pool, not in a host's queue: the pool scheduler locks its own
	}
	if errors.Is(err, ErrNotFound) || err == nil && !r.placedOnRelease() {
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
	} else {
		rows, err := tx.Query(ctx, "SELECT DISTINCT host FROM host_keys WHERE account_id = $1", r.Account)
		if err != nil {
			return err
		}
		all, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		hosts = append(hosts, all...)
	}
	return lockQueues(ctx, tx, hosts...)
}

// hintedRepo is repos, or for a queued run without any whose input opens with a "Repo:" line, the
// repository that names. Its finder still chooses the project, so the line chooses among permanent hosts
// only, never a burst devbox (devboxAllows): among is that repository when one of those reports it, and
// repos when none does. wait, for finderHome, is that repository when any host of the account's reports it.
func hintedRepo(ctx context.Context, tx pgx.Tx, r run, repos []repoRef) (among, wait []repoRef, _ error) {
	repo := extractRequestedRepoPrefix(r.Input)
	if len(repos) > 0 || r.Status != Queued || repo == "" || r.Def.normalized().Project.Mode != ProjectMatch {
		return repos, repos, nil
	}
	hint := []repoRef{{r.Def.Host, repo}}
	reporting, err := reportingHosts(ctx, tx, r.Account, hint)
	if err != nil || len(reporting) == 0 {
		return repos, repos, err
	}
	for _, h := range reporting {
		if box, err := IsDevbox(ctx, tx, h); err != nil || !box {
			return hint, hint, err
		}
	}
	return repos, hint, nil
}

// placedOnRelease says whether r, which waits on dependencies, is placed when they are done
// (placeReleased): nobody named its host, and its routes are not read from Git on that host.
func (r run) placedOnRelease() bool {
	return r.HostAuto || r.unpinned() && r.Def.Project.TreeSource == nil
}

// placeReleased places a run nobody named a host for whose dependencies are done, before its release
// checks its repository on its host: on the connected, available host with its repository that has the
// most room (mostRoom) and has had room most of the last hours, or as often as its own host (usualHosts),
// else a host that usually has room but none now (its own first), where it queues. With none of those it
// stays with its own host, connected or not, unless that will not do (releaseHosts): then any connected one with the repository will. With none
// connected, it goes to a host of the account's that reports it. It stays when its host is one of those,
// or when no host of the account's reports the repository (the release then fails it, saying so).
// The caller holds lockReleaseQueues and the run's row, and read the usual room before (withReleaseRoom).
func (e *Engine) placeReleased(ctx context.Context, tx pgx.Tx, r run) (run, error) {
	if !r.placedOnRelease() {
		return r, nil
	}
	if r.Priority == PriorityImmediate && !r.HostAuto && r.Host == r.Def.Host {
		if off, err := e.onlyDisconnected(ctx, tx, r.Host); err != nil || off {
			return r, err
		}
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return r, err
	}
	w := r.work(repos)
	if !r.HostAuto && !r.ProjectSelected && r.Def.normalized().Project.Mode == ProjectMatch {
		_, explicit, err := requestedRepoForRunTx(ctx, tx, r)
		if err != nil {
			return r, err
		}
		w.unchosen = !explicit // only host auto lets its "Repo:" line put it on a burst devbox here
	}
	hosts, err := e.eligibleHosts(ctx, tx, w)
	if err != nil {
		return r, err
	}
	target, why := "", ""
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
		var ref repoRef
		if len(repos) > 0 {
			ref = repos[0]
		}
		read := usualFrom(ctx)
		ask := r.asks(ref, len(repos) > 0, r.Priority, rk.Tier)
		if target, why, err = e.mostRoom(ctx, tx, read.movable(hosts), r.Def.Host, ask); err != nil {
			return r, err
		}
		usual := read.usual(hosts)
		if target == "" && len(usual) == 0 { // its own host is not among them, and none of them usually has room
			if len(repos) == 0 {
				return r, nil
			}
			if reporting, err := e.releaseHosts(ctx, tx, repos, w); err != nil || slices.Contains(reporting, r.Host) {
				return r, err
			}
			usual = hosts // its own host will not do: it lacks the repository, or is a devbox the run cannot use
			if target, why, err = e.mostRoom(ctx, tx, usual, r.Def.Host, ask); err != nil {
				return r, err
			}
		}
		if target == "" {
			target = preferring(usual, r.Host)[0]
			why = target + " can take it, but has no room yet"
		}
	} else if len(repos) == 0 {
		return r, nil // its finder needs no repository: its own host will do once connected
	} else {
		reporting, err := e.releaseHosts(ctx, tx, repos, w)
		if err != nil || len(reporting) == 0 || slices.Contains(reporting, r.Host) {
			return r, err
		}
		target = reporting[0]
		why = fmt.Sprintf("%s reports %s", target, strings.Join(repoDirs(repos), " and "))
		if err := lockQueue(ctx, tx, target); err != nil {
			return r, err
		}
	}
	if target == r.Host {
		return r, nil
	}
	if err := e.moveRunHost(ctx, tx, r, target, "auto", "nobody named a machine for it, released from its dependencies: "+why); err != nil {
		return r, err
	}
	return scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID))
}

// releaseHosts are the hosts, connected or not, where a released run may wait: of w's account, with every
// one of repos, that w may go to, and no burst devbox that is not ready.
func (e *Engine) releaseHosts(ctx context.Context, tx pgx.Tx, repos []repoRef, w devboxWork) ([]string, error) {
	hosts, err := reportingHosts(ctx, tx, w.account, repos)
	if err != nil {
		return nil, err
	}
	if hosts, err = allowedHosts(ctx, tx, hosts, w); err != nil {
		return nil, err
	}
	return e.withoutUnreadyBoxes(ctx, tx, hosts)
}

// eligibleHosts are w's account's hosts, by name, that can take a placed run now: connected (a stream
// seen in the last minute, as host_status.online), not draining or away (hostAway), with every
// project w works in (repo_places.go), no laptop but w's own, and no burst devbox unless w may go to
// one (devbox_logins.go). When w names no project, its finder may pick any its workflow's host has, so
// only a host with all of those will do. Every path that places or moves a run by itself chooses among
// these.
func (e *Engine) eligibleHosts(ctx context.Context, tx pgx.Tx, w devboxWork) ([]string, error) {
	places, err := loadRepoPlaces(ctx, tx, w.account)
	if err != nil {
		return nil, err
	}
	return e.availableHosts(ctx, tx, w, func(h string) bool {
		if len(w.repos) == 0 {
			return places.hasAllOf(h, w.own[0])
		}
		return places.has(h, w.repos)
	})
}

// finderHome is where r waits on host auto: its own host, unless r works in no repository yet (repos, as
// eligibleHosts is given them) and that lacks one its workflow's host reports, which its finder may pick.
// Then it is its workflow's host or, when that is a burst devbox r may not use, the permanent one a new
// run would go to ("" when there is none). has says whether home has them all.
func finderHome(ctx context.Context, tx pgx.Tx, r run, repos []repoRef) (home string, has bool, _ error) {
	if len(repos) > 0 {
		return r.Host, true, nil
	}
	places, err := loadRepoPlaces(ctx, tx, r.Account)
	if err != nil || places.hasAllOf(r.Host, r.Def.Host) {
		return r.Host, true, err
	}
	if box, err := IsDevbox(ctx, tx, r.Def.Host); err != nil || !box {
		return r.Def.Host, true, err
	}
	if ok, err := devboxAllows(ctx, tx, r.work(nil)); err != nil || ok {
		return r.Def.Host, true, err
	}
	home, _, err = resolveHomeHost(ctx, tx, run{Account: r.Account, Host: r.Def.Host, Def: r.Def}, nil)
	return home, places.hasAllOf(home, r.Def.Host), err
}

// lacksRepositoryOf says why a finder run leaves host for home (finderHome).
func lacksRepositoryOf(host, home string) string {
	return fmt.Sprintf("%s lacks a repository that %s, its workflow's own, has", host, home)
}

// onlyDisconnected says whether host would take new work (hostAway) but is not connected now.
func (e *Engine) onlyDisconnected(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var off bool
	if err := tx.QueryRow(ctx, "SELECT NOT EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND stream_id IS NOT NULL AND last_seen > $2)",
		host, e.Now().Add(-time.Minute)).Scan(&off); err != nil || !off {
		return false, err
	}
	away, err := e.hostAway(ctx, tx, host)
	return away == "", err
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
		return bad("host auto: no host of this account's that can take this run is connected and available now (a computer that comes and goes is used only when named, and a burst devbox takes only the work that settings lists in scope devbox_work)")
	}
	return bad("host auto: no connected, available host of this account's that can take this run reports %s (host_repositories lists them; a computer that comes and goes is used only when named, and a burst devbox takes only the work that settings lists in scope devbox_work)", strings.Join(repoDirs(repos), " and "))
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

type launchReposKey struct{}

// withLaunchRepos limits where ctx's new run is placed to repos, the only repositories the agent token
// that launches it may launch in (none: no limit).
func withLaunchRepos(ctx context.Context, repos []string) context.Context {
	return context.WithValue(ctx, launchReposKey{}, repos)
}

// launchableHosts are those of hosts where a new run in repos would work in a repository its token
// lists (withLaunchRepos), by the check LaunchWithAgentToken makes once it has started: a run on a host
// is known by its folder there, so another folder for the same repository is refused.
func launchableHosts(ctx context.Context, tx pgx.Tx, account int64, hosts []string, repos []repoRef) ([]string, error) {
	allowed, _ := ctx.Value(launchReposKey{}).([]string)
	if len(allowed) == 0 || len(repos) == 0 {
		return hosts, nil
	}
	places, err := loadRepoPlaces(ctx, tx, account)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool {
		dir, _ := places.on(h, repos[0])
		return !slices.Contains(allowed, runAgentTokenRepo(dir, ""))
	}), nil
}

// placeNewRun chooses the host for a new run of d that nobody named one for (auto: for host auto): the
// eligible host with the most room (mostRoom); with none that has room, the workflow's own if that has the
// run's repository (waitingHost), else, as for host auto, the first eligible, where the run queues until one
// has room. why says why, in words ("" when there was nothing to choose); waits does instead when none has
// room, for a run that then queues (its workflow's own may start it all the same). It holds the queue locks of
// every host it chose among and of the one where the run ends up waiting, all taken in name order. With deps,
// the run waits for them, not for room: it is only placed. A run not on auto that no host can be chosen for
// keeps its workflow's, and what that host lacks is said there; so does one on auto that names no repository,
// when no available host has all its workflow's has. Immediate work whose own machine is only disconnected
// stays there too: that is brief, and it may need a login kept there. An agent token's launch limit leaves out
// the hosts it would be refused on (launchableHosts).
func (e *Engine) placeNewRun(ctx context.Context, tx pgx.Tx, account int64, d Definition, workflowID, input, explicitRepo, priority string, candidateTier int, auto, deps bool) (host, why, waits string, _ error) {
	if priority == PriorityImmediate && !auto {
		if off, err := e.onlyDisconnected(ctx, tx, d.Host); err != nil || off {
			return d.Host, "", "", err
		}
	}
	required, optional, err := placementRepos(d, input, explicitRepo)
	if err != nil {
		if !auto {
			return d.Host, "", "", nil
		}
		return "", "", "", err
	}
	repos := required
	if optional != "" {
		repos = []repoRef{{d.Host, optional}}
	}
	hosts, err := e.eligibleHosts(ctx, tx, newWork(ctx, account, workflowID, d.Host, repos))
	if err != nil {
		return "", "", "", err
	}
	if len(hosts) == 0 && optional != "" {
		reporting, err := reportingHosts(ctx, tx, account, repos)
		if err != nil {
			return "", "", "", err
		}
		if len(reporting) == 0 { // no host has the named repository, not even one that is down: the finder picks one
			repos = nil
			if hosts, err = e.eligibleHosts(ctx, tx, newWork(ctx, account, workflowID, d.Host, nil)); err != nil {
				return "", "", "", err
			}
		}
	}
	if hosts, err = launchableHosts(ctx, tx, account, hosts, repos); err != nil {
		return "", "", "", err
	}
	if len(hosts) > 0 {
		if hosts, err = e.filterDevboxLifetime(ctx, tx, hosts, account, workflowID, e.Now()); err != nil {
			return "", "", "", err
		}
	}
	if len(hosts) == 0 {
		if deps || !auto {
			return d.Host, "", "", nil // an upstream run may yet set the repository up: placeReleased places it when released
		}
		if len(repos) == 0 {
			available, err := e.availableHosts(ctx, tx, newWork(ctx, account, workflowID, d.Host, nil), func(string) bool { return true })
			if err != nil || len(available) > 0 {
				return d.Host, "", "", err
			}
		}
		return "", "", "", noEligibleHost(repos)
	}
	// Only a host that can run the plan's models; with none, the run queues on one of the others,
	// saying which provider is missing, until one can.
	needs := d.modelNeeds(account, d.Project.Mode == ProjectMatch && explicitRepo == "")
	capable, err := capableHosts(ctx, tx, hosts, needs)
	if err != nil {
		return "", "", "", err
	}
	if len(capable) > 0 {
		hosts = capable
	}
	hosts = preferring(hosts, d.Host)
	if deps {
		return hosts[0], "", "", nil
	}
	wait := hosts[0] // where it waits when none has room
	if !auto {
		if wait, err = e.waitingHost(ctx, tx, account, d, workflowID, input, explicitRepo, hosts, repos); err != nil {
			return "", "", "", err
		}
	}
	if err := lockQueues(ctx, tx, append([]string{wait}, hosts...)...); err != nil {
		return "", "", "", err
	}
	var repo repoRef
	if len(repos) > 0 {
		repo = repos[0]
	}
	a := asking{needs: needs, account: account, workflowID: workflowID, ref: repo, selected: len(repos) > 0, priority: priority, tier: candidateTier}
	if host, why, err = e.mostRoom(ctx, tx, hosts, d.Host, a); err != nil || host != "" {
		if len(hosts) == 1 {
			why = ""
		}
		return host, why, "", err
	}
	if len(hosts) == 1 && hosts[0] == wait {
		return wait, "", "", nil
	}
	return wait, "", waitsHere(wait, d.Host), nil
}

// waitingHost is where a new run of d in repos that nobody named a host for waits when none of hosts, those
// it may start on, has room: its workflow's, or where that sends it home to, by the rule its start goes by,
// so the start locks no other queue later. That need not be one of hosts, as it may only be away for now,
// but it must have repos, in a folder the run's token may launch in: else the run waits on the first of hosts.
func (e *Engine) waitingHost(ctx context.Context, tx pgx.Tx, account int64, d Definition, workflowID, input, explicitRepo string, hosts []string, repos []repoRef) (string, error) {
	own, _, err := e.newRunHost(ctx, tx, account, workflowID, d, d.Host, "", input, explicitRepo)
	var refusal *Refusal
	if errors.As(err, &refusal) {
		own = d.Host // the start is refused, if it comes to that
	} else if err != nil {
		return "", err
	}
	if len(repos) == 0 || slices.Contains(hosts, own) {
		return own, nil
	}
	having, err := reportingHosts(ctx, tx, account, repos)
	if err != nil {
		return "", err
	}
	if having, err = launchableHosts(ctx, tx, account, having, repos); err != nil {
		return "", err
	}
	if !slices.Contains(having, own) {
		return hosts[0], nil
	}
	return own, nil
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

// errMovedMeanwhile ends a try of MoveRunHost whose run moved, or was released, before it held the queues.
var errMovedMeanwhile = errors.New("the run moved meanwhile")

// MoveRunHost moves account's queued run to host to ("auto": to the eligible host with the most room,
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
	move := func(tx pgx.Tx) error {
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
		var home string // on auto, where it waits when none has room
		var toBox bool
		if to == HostAuto {
			among, wait, err := hintedRepo(ctx, tx, r, repos)
			if err != nil {
				return err
			}
			if hosts, err = e.eligibleHosts(ctx, tx, r.work(among)); err != nil {
				return err
			}
			if hosts, err = e.filterDevboxLifetime(ctx, tx, hosts, account, r.WorkflowID, e.Now()); err != nil {
				return err
			}
			if home, _, err = finderHome(ctx, tx, r, wait); err != nil {
				return err
			}
			if home == "" {
				return noEligibleHost(nil)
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
				if landingBar(barred) {
					return conflict("this run left a burst devbox to land: landing and deploying run on a permanent host")
				}
				if barred == "returned" {
					return conflict("this run already came back from a burst devbox, where a login it needs was missing: it stays on a permanent host")
				}
				if waits, err := savedWorkWaits(ctx, tx, r.ID); err != nil {
					return err
				} else if waits {
					return conflict("this run has saved work from a burst devbox, which only a permanent host may collect: it starts on one")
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
			hosts, home = []string{to}, to
		}
		// Queue locks before the run's row, as everywhere else; several, in name order.
		if err := lockQueues(ctx, tx, append([]string{r.Host, home}, hosts...)...); err != nil {
			return err
		}
		if why, err := movableReason(ctx, tx, r.ID); err != nil || why != "" {
			if err != nil {
				return err
			}
			return conflict("%s", why)
		}
		before := r
		if r, err = scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID)); err != nil {
			return err
		}
		if r.Host != before.Host || r.Status != before.Status {
			return errMovedMeanwhile // what was chosen, and the queues locked, were for where it was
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
		goHome := func() error {
			why := lacksRepositoryOf(r.Host, r.Def.Host)
			msg = fmt.Sprintf("set to host auto and moved from %s to %s, where it waits: %s", r.Host, home, why)
			return e.moveRunHost(ctx, tx, r, home, "auto", "host auto, set by "+moverWords(ctx)+": "+why)
		}
		if r.Status == WaitingDependency {
			// Placed for good when its dependencies are done (placeReleased); meanwhile on a
			// connected host with its repository, when its own is not one.
			if len(hosts) > 0 && !slices.Contains(hosts, r.Host) {
				msg = fmt.Sprintf("set to host auto and moved from %s to %s, which has its repository; it is placed again when its dependencies are done", r.Host, hosts[0])
				return e.moveRunHost(ctx, tx, r, hosts[0], "auto", "host auto, set by "+moverWords(ctx)+": "+hosts[0]+" has its repository")
			}
			if len(hosts) == 0 && home != r.Host {
				return goHome()
			}
			msg = fmt.Sprintf("set to host auto: it waits on its dependencies on %s, and is placed on a host with its repository when they are done", r.Host)
			return e.event(ctx, tx, r, "moved", nil, nil, msg)
		}
		rk, err := runQueueRankTx(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		h, why, err := e.mostRoom(ctx, tx, hosts, r.Def.Host, r.asks(repoRef{r.Host, r.Repo}, r.ProjectSelected, r.Priority, rk.Tier))
		if err != nil {
			return err
		}
		if h == "" && home != r.Host {
			return goHome()
		}
		if h == "" || h == r.Host {
			msg = fmt.Sprintf("set to host auto: it waits on %s, and goes to the machine with its repository that has the most room once any can start it", r.Host)
			return e.event(ctx, tx, r, "moved", nil, nil, msg)
		}
		msg = fmt.Sprintf("set to host auto and moved from %s to %s: %s", r.Host, h, why)
		return e.moveRunHost(ctx, tx, r, h, "auto", "host auto, set by "+moverWords(ctx)+": "+why)
	}
	// Each try is a new transaction, so it takes its queue locks in name order from none.
	err := errMovedMeanwhile
	for try := 0; try < 5 && errors.Is(err, errMovedMeanwhile); try++ {
		err = pgx.BeginFunc(ctx, e.p, move)
	}
	if errors.Is(err, errMovedMeanwhile) {
		err = conflict("this run is being moved by something else too: try again")
	}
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
// (devbox_logins.go), has the repository and has room. A permanent host must also have had room most of
// the last hours, or as often as the run's own host (usual_room.go). A run on a host someone named stays
// there. One whose maker is unknown (host_named NULL) is moved once, after waiting there longer than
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

// whyHere is what a run r that waits on its host, and that the queue may move at once, adds to why it
// waits: which hosts with room now it was kept from, as they usually lack it (notePassedOver, for a run
// that may move only after a long wait too), and ("" for any other) which other hosts cannot take it only
// because it is not clear which of several folders is its project (repoPlaces.unclear), and that it waits there though nobody named the
// host. They are the hosts replaceOne would choose among otherwise. places are r's account's.
func (e *Engine) whyHere(ctx context.Context, tx pgx.Tx, r run, places repoPlaces) (string, error) {
	if r.Status != Queued || len(places) < 2 {
		return "", nil
	}
	var movable bool
	if err := tx.QueryRow(ctx, "SELECT "+unbegunSQL+" AND (r.host_auto OR "+mayOverflowSQL+") FROM workflow_runs r WHERE r.id = $1", r.ID).Scan(&movable); err != nil {
		return "", err
	}
	passed := passedOverNote(ctx, r)
	if !movable {
		if passed != "" {
			passed = "; it stays on " + ownWords(r.Host, r.Def.Host) + ": " + passed
		}
		return passed, nil
	}
	unclear, err := e.keptByUnclearProject(ctx, tx, r, places)
	if err != nil {
		return "", err
	}
	if unclear != "" {
		unclear = "; " + unclear
	}
	if passed != "" {
		return unclear + "; nobody named a machine for it, but it stays on " + ownWords(r.Host, r.Def.Host) + ": " + passed, nil
	}
	return unclear + waitsHere(r.Host, r.Def.Host), nil
}

// keptByUnclearProject says which other hosts cannot take r only because its project is unclear, or "".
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
	ctx = withCPUReads(ctx)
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
	among, wait, err := hintedRepo(ctx, tx, r, repos)
	if err != nil {
		return err
	}
	hosts, err := e.eligibleHosts(ctx, tx, r.work(among))
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return h == r.Host })
	// A finder run nobody named a host for leaves one without its workflow's host's repositories, room or
	// not, unless where it would wait lacks one too (finderHome): then no host it may use has them all.
	home, leaves := r.Host, false
	if r.HostAuto || r.unpinned() {
		var has bool
		if home, has, err = finderHome(ctx, tx, r, wait); err != nil {
			return err
		}
		if leaves = has && home != r.Host; !leaves {
			home = r.Host
		}
	}
	if others, err = capableHosts(ctx, tx, others, runModelNeeds(r)); err != nil || len(others) == 0 && !leaves {
		return err
	}
	if others, err = e.filterDevboxLifetime(ctx, tx, others, r.Account, r.WorkflowID, e.Now()); err != nil || len(others) == 0 && !leaves {
		return err
	}
	usual, err := e.usualHosts(ctx, tx, others, r, repoRef{r.Host, r.Repo}, r.ProjectSelected)
	if err != nil {
		return err
	}
	all := others
	others = usual.movable(all)
	if err := lockQueues(ctx, tx, append([]string{r.Host, home}, others...)...); err != nil {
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
	ask := r.asks(repoRef{r.Host, r.Repo}, r.ProjectSelected, priority, rk.Tier)
	if leaves && (r.HostAuto || overflows) {
		h, _, err := e.mostRoom(ctx, tx, others, r.Def.Host, ask)
		if err != nil {
			return err
		}
		return e.moveRunHost(ctx, tx, r, cmp.Or(h, home), "auto", "nobody named a machine for it: "+lacksRepositoryOf(r.Host, r.Def.Host))
	}
	// A run its own host has room for stays: the queue starts it there.
	if h, err := e.firstWithRoom(ctx, tx, []string{r.Host}, ask); err != nil || h != "" {
		return err
	}
	// mostRoom is the host it goes to; with none, the run says which with room now it was kept from.
	mostRoom := func() (host, why string, err error) {
		if host, why, err = e.mostRoom(ctx, tx, others, r.Def.Host, ask); err == nil && host == "" {
			err = e.notePassedOver(ctx, tx, r, usual, all, ask)
		}
		return host, why, err
	}
	if r.HostAuto {
		h, why, err := mostRoom()
		if err != nil || h == "" {
			return err
		}
		return e.moveRunHost(ctx, tx, r, h, "auto", fmt.Sprintf("host auto: %s has no room, and %s", r.Host, why))
	}
	// Re-home unlaunched queued runs from primary hosts immediately onto any ready burst devbox
	// that reports the required repository, has room, and has enough remaining lifetime.
	if !hostEphemeral {
		burstOthers, err := e.readyBurstHosts(ctx, tx, r.Account, r.WorkflowID, others)
		if err != nil {
			return err
		}
		if len(burstOthers) > 0 {
			h, err := e.firstWithRoom(ctx, tx, burstOthers, ask)
			if err != nil {
				return err
			}
			if h != "" {
				return e.moveRunHost(ctx, tx, r, h, "burst", fmt.Sprintf("re-homed from %s to ready devbox %s", r.Host, h))
			}
		}
	}
	if overflows {
		h, why, err := mostRoom()
		if err != nil || h == "" {
			return err
		}
		return e.moveRunHost(ctx, tx, r, h, "auto", fmt.Sprintf("nobody named a machine for it: %s has no room, and %s", r.Host, why))
	}
	if replaced || e.Limits.ReplaceAfter <= 0 || e.Now().Before(queuedAt.Add(e.Limits.ReplaceAfter)) {
		return nil
	}
	h, why, err := mostRoom()
	if err != nil || h == "" {
		return err
	}
	return e.moveRunHost(ctx, tx, r, h, "replace", fmt.Sprintf("queued on %s for longer than %.0f minutes; %s", r.Host, e.Limits.ReplaceAfter.Minutes(), why))
}
