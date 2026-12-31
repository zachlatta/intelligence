package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// One merge at a time for each repository, the oldest branch first. A merge is a container of its own on any V2
// host (the engine of the older queue's releases: container_trains.go, runner.Manager.Train): it merges with a login
// that only reads, runs the checks on the result, asks here for the lease and one short login to push, and pushes.
// Its row in repo_merge_trains is in the state merging, which nothing of the older queue looks for:
//
//	checking → pushing (lease given) → over: merged or unmerged
//	                  ↘ uncertain (nobody knows how the push ended) → a fresh read of GitHub settles it
//
// Nothing here needs the run: it may have ended before its branch is looked at.

const (
	// mergeTries is how often a branch is tried without a verdict on it (a computer that went away, a target that fails
	// the check by itself) before somebody has to look.
	mergeTries = 5
	// mergeMoves is after how many merges that found their target moved somebody is told.
	mergeMoves    = 5
	mergeTryAgain = 2 * time.Minute // times the tries so far
	// mergeSettle is how long after its logins ended a push that nobody heard of can still not have arrived.
	mergeSettle = 5 * time.Minute
)

type mergeBranch struct {
	ID                            int64
	Account                       int64
	Run, Repo, Target, SHA, Title string
	State, Train                  string
	Tries                         int
	AgentTries                    int
	AgentReason                   string
}

const mergeBranchCols = `b.id, b.account_id, b.run_id::text, b.repo, b.target, b.sha, b.title, b.state, coalesce(b.train_id::text, ''), b.tries, b.agent_tries, b.agent_reason`

func (b mergeBranch) key() queueRepo { return queueRepo{b.Account, b.Repo} }

// reconcileMerges does all that is due. Only the server that leads starts a merge.
func (e *Engine) reconcileMerges(ctx context.Context) error {
	if e.CheckRepo == nil || e.RunCreds == nil || e.SecretBox == nil {
		return nil // this server runs no V2 containers
	}
	now := e.Now()
	errs := []error{
		pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			if err := dropBranches(ctx, tx, now, mergeRemoved, fellWhy,
				"id IN (SELECT b.id FROM merge_branches b WHERE (b.state IN ('waiting', 'stuck') OR b.state = 'agent' AND b.agent_run_id IS NULL AND b.carried_by IS NULL) AND "+branchFell+")"); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE merge_branches b
				SET state = 'stuck', carried_by = NULL, detail = $1, updated_at = $2
				WHERE b.state = 'agent' AND b.carried_by IN (SELECT c.id FROM merge_branches c WHERE c.state = 'removed')`,
				"The merge agent's combined branch could not be merged: "+fellWhy, now)
			return err
		}),
		e.settleMerges(ctx),
		e.reconcileMergeAgents(ctx),
	}
	rows, err := e.p.Query(ctx, `SELECT DISTINCT b.account_id, b.repo FROM merge_branches b WHERE b.state = 'waiting'
		AND NOT EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = b.account_id AND w.stopped) ORDER BY 1, 2 LIMIT 500`)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	repos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepo, error) {
		var k queueRepo
		return k, row.Scan(&k.account, &k.repo)
	})
	errs = append(errs, err)
	for _, k := range repos {
		errs = append(errs, e.startMerge(ctx, k))
	}
	return errors.Join(append(errs, e.followMerged(ctx), e.matchTargets(ctx), e.tellMerges(ctx))...)
}

// startMerge starts the merge of k's oldest branch, when nothing else merges or lands there.
func (e *Engine) startMerge(ctx context.Context, k queueRepo) error {
	if !e.canStartContainerTrain() {
		return nil
	}
	// A repository that GitHub does not let us read now costs no container: its branch waits, and says why.
	b, err := readMergeBranch(e.p.QueryRow(ctx, `SELECT `+mergeBranchCols+` FROM merge_branches b WHERE b.account_id = $1 AND b.repo = $2 AND b.state = 'waiting' AND (b.next_try IS NULL OR b.next_try <= $3)
		AND NOT EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = b.account_id AND w.stopped)
		AND NOT EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.account_id = b.account_id AND t.repo = b.repo AND t.state = 'merging' AND t.release_phase <> 'watching') ORDER BY b.id LIMIT 1`,
		k.account, k.repo, e.Now()))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, rerr := e.readTarget(ctx, k, b.Target); rerr != nil {
		return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			return b.note(ctx, tx, "GitHub cannot be read, so it waits: "+rerr.Error(), e.Now())
		})
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		lane, err := e.mergeLane(ctx, tx, k)
		if err != nil {
			return err
		}
		if stopped, err := mergingStopped(ctx, tx, k.account); err != nil || stopped {
			return err
		}
		var active bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state = 'merging' AND release_phase <> 'watching')`,
			k.account, k.repo).Scan(&active); err != nil || active {
			return err
		}
		b, err := readMergeBranch(tx.QueryRow(ctx, `SELECT `+mergeBranchCols+` FROM merge_branches b WHERE b.account_id = $1 AND b.repo = $2 AND b.state = 'waiting' AND (b.next_try IS NULL OR b.next_try <= $3) AND NOT `+branchFell+` ORDER BY b.id LIMIT 1 FOR UPDATE`, k.account, k.repo, e.Now()))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if busy, err := e.landBusy(ctx, tx, k, lane); err != nil {
			return err
		} else if busy {
			return b.note(ctx, tx, "Another landing of this project goes first.", e.Now())
		}
		if wait, err := e.mergeTurn(ctx, tx, k); err != nil {
			return err
		} else if wait != "" {
			return b.note(ctx, tx, wait, e.Now())
		}
		var bundle runner.ContainerTrainItem
		if err := tx.QueryRow(ctx, `SELECT sha256, bytes FROM merge_bundles WHERE branch_id = $1`, b.ID).Scan(&bundle.BundleSHA, &bundle.BundleBytes); err != nil {
			return err
		}
		bundle.RunID, bundle.HeadSHA, bundle.Title, bundle.BundleID = b.Run, b.SHA, b.Title, fmt.Sprintf("merge-%d", b.ID)
		started, err := e.startMergeContainer(ctx, tx, b, "checking", lane, []runner.ContainerTrainItem{bundle},
			runner.MergeSpec{BranchID: b.ID, Message: runner.MergeMessage(b.Title, b.Target)}, containerTrainTTL)
		if err != nil {
			return err
		}
		if started == "" {
			return b.note(ctx, tx, "No computer can merge it now.", e.Now())
		}
		_, err = tx.Exec(ctx, `UPDATE merge_branches SET state = 'merging', train_id = $2, started_at = $3, detail = '', files = '{}', updated_at = $3 WHERE id = $1`, b.ID, started, e.Now())
		return err
	})
	if errors.Is(err, errContainerReleaseStopped) {
		return nil
	}
	return err
}

// mergeLane is what k's merges and every other landing of it hold in turn.
func (e *Engine) mergeLane(ctx context.Context, tx pgx.Tx, k queueRepo) (string, error) {
	a, _, err := e.authority(ctx, tx, k)
	return cmp.Or(a.lane(k), k.repo), err
}

func readMergeBranch(row pgx.Row) (mergeBranch, error) {
	var b mergeBranch
	err := row.Scan(&b.ID, &b.Account, &b.Run, &b.Repo, &b.Target, &b.SHA, &b.Title, &b.State, &b.Train, &b.Tries, &b.AgentTries, &b.AgentReason)
	return b, err
}

func (b mergeBranch) note(ctx context.Context, tx pgx.Tx, why string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE merge_branches SET detail = $2, updated_at = $3 WHERE id = $1 AND detail <> $2`, b.ID, why, now)
	return err
}

// startMergeContainer records and queues a container for b, and returns its id, "" when no host can take it.
func (e *Engine) startMergeContainer(ctx context.Context, tx pgx.Tx, b mergeBranch, phase, lane string, items []runner.ContainerTrainItem, spec runner.MergeSpec, ttl time.Duration) (string, error) {
	host, cpus, mem, err := e.pickContainerTrainHost(ctx, tx, b.Account)
	if err != nil || host == "" {
		return "", err
	}
	image, err := e.latestRuntimeImage(ctx, tx)
	if err != nil || image == "" {
		return "", err
	}
	var repo string
	if err := tx.QueryRow(ctx, `SELECT repo FROM workflow_runs WHERE id = $1`, b.Run).Scan(&repo); err != nil {
		return "", err
	}
	now := e.Now()
	deadline := now.Add(ttl)
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, runtime, release_phase, release_lane, release_until, merge_branch_id, created_at)
		VALUES ($1, $2, 'land', 'merging', $3, 'container', $4, nullif($5, ''), $6, $7, $8) RETURNING id::text`,
		b.Account, b.Repo, host, phase, lane, deadline, b.ID, now).Scan(&id); err != nil {
		return "", err
	}
	args := runner.ContainerTrainArgs{TrainID: id, Repo: repo, Branch: b.Target, Image: image, Items: items, PidsLimit: containerTrainPidsLimit, Deadline: deadline, Merge: &spec}
	args.CPUs, args.MemoryMB = containerTrainResources(cpus, mem)
	if err := args.Validate(); err != nil {
		return "", fmt.Errorf("building a merge's arguments: %w", err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	cmd, err := fleet.EnqueueTx(ctx, tx, host, hostclient.RunContainerTrainKind, raw, ttl, now)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET command_id = $2 WHERE id = $1`, id, cmd.ID); err != nil {
		return "", err
	}
	if !e.canStartContainerTrain() {
		return "", errContainerReleaseStopped // roll it all back
	}
	return id, nil
}

// isMerge says whether train merges a pushed branch, and which.
func (e *Engine) isMerge(ctx context.Context, account int64, train string) (branch int64, err error) {
	err = e.p.QueryRow(ctx, `SELECT coalesce(merge_branch_id, 0) FROM repo_merge_trains WHERE id = $1::uuid AND account_id = $2`, train, account).Scan(&branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return branch, err
}

// mintMerge gives the container of a merge under way its logins. The root one lasts as long as the merge may take and
// no idle time ends it, since the checks can run for hours without a word: the merge's end, on any path, revokes it.
func (e *Engine) mintMerge(ctx context.Context, account int64, host, train, container string) (runner.TrainCredential, error) {
	var left time.Duration
	if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var state, phase, at, held string
		var until time.Time
		if err := tx.QueryRow(ctx, `SELECT state, coalesce(release_phase, ''), host, container_id, release_until FROM repo_merge_trains WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`,
			train, account).Scan(&state, &phase, &at, &held, &until); err != nil {
			return err
		}
		switch {
		case at != host:
			return forbidden("this merge is another host's")
		case state != "merging" || phase != "checking" && phase != "watching" || !e.Now().Before(until):
			return conflict("this merge is over")
		case held != "" && held != container:
			return conflict("another container already merges this")
		}
		if stopped, err := mergingStopped(ctx, tx, account); err != nil {
			return err
		} else if stopped {
			return conflict("merging is switched off")
		}
		left = until.Sub(e.Now())
		_, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET container_id = $2 WHERE id = $1::uuid`, train, container)
		return err
	}); err != nil {
		return runner.TrainCredential{}, err
	}
	owner := runcreds.Owner{TrainID: train}
	root, _, err := e.RunCreds.Mint(ctx, runcreds.MintRequest{AccountID: account, Host: host, Owner: owner, ContainerID: container, Generation: 1, HardTTL: left, IdleTimeout: left})
	if err != nil {
		return runner.TrainCredential{}, err
	}
	tok, gw, err := e.RunCreds.MintGateway(ctx, root.Reveal(), runcreds.Binding{Host: host, ContainerID: container, Owner: owner},
		runcreds.GatewaySpec{Routes: []string{gatewayauth.RouteGit, gatewayauth.RouteEgress}, TTL: left})
	if err != nil {
		_ = e.RevokeTrainCredentials(ctx, account, host, train, "anomaly")
		return runner.TrainCredential{}, err
	}
	return runner.TrainCredential{RootToken: root.Reveal(), GatewayToken: tok.Reveal(), GatewayURL: e.GatewayURL, ExpiresAt: gw.ExpiresAt, AccountID: account}, nil
}

// MergeBundle is the commits that train merges, for the host that merges them now.
func (e *Engine) MergeBundle(ctx context.Context, account int64, host, train, bundle string) ([]byte, error) {
	if !uuidRe.MatchString(train) {
		return nil, ErrNotFound
	}
	var id int64
	var sealed []byte
	err := e.p.QueryRow(ctx, `SELECT m.branch_id, m.sealed FROM repo_merge_trains t JOIN merge_bundles m ON m.branch_id = t.merge_branch_id
		WHERE t.id = $1::uuid AND t.account_id = $2 AND t.host = $3 AND t.state = 'merging' AND t.release_phase = 'checking' AND $4 = 'merge-' || m.branch_id`,
		train, account, host, bundle).Scan(&id, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return e.SecretBox.Open(sealed, bundleAAD(id))
}

// readTarget reads k's branch from GitHub now, through the secret broker. Anything unclear is an error.
func (e *Engine) readTarget(ctx context.Context, k queueRepo, branch string) (secretbroker.GitHubRepoCheck, error) {
	read := e.ReadBranch
	if read == nil {
		return secretbroker.GitHubRepoCheck{}, errors.New("no way to read the branch")
	}
	chk, err := read(ctx, k.account, k.repo, branch)
	if err == nil && (!chk.OK || chk.Branch != branch || !commitRe.MatchString(chk.BaseSHA) || len(chk.History) == 0 || chk.History[0].SHA != chk.BaseSHA) {
		err = errors.New(cmp.Or(chk.Reason, "GitHub's answer about the branch is not complete"))
	}
	return chk, err
}

// leaseMerge is the last look before the push to GitHub. It gives the lease and a login of a few minutes only when the
// container is the one that merges the branch now, the merge is of the approved commit and nothing took the approval
// back, the checks passed, the target is still where the merge was made, and nothing else has the branch.
func (e *Engine) leaseMerge(ctx context.Context, cred runcreds.Credential, binding runcreds.Binding, root, train string, req runner.TrainLeaseRequest) (runner.TrainLeaseResponse, error) {
	account := cred.AccountID
	b, err := readMergeBranch(e.p.QueryRow(ctx, `SELECT `+mergeBranchCols+` FROM merge_branches b JOIN repo_merge_trains t ON t.merge_branch_id = b.id WHERE t.id = $1::uuid AND t.account_id = $2`, train, account))
	if err != nil {
		return runner.TrainLeaseResponse{}, err
	}
	// Whoever has the branch is asked for first: the host asks every few seconds while it waits, and GitHub needs no such load.
	var busy bool
	if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		lane, err := e.mergeLane(ctx, tx, b.key())
		if err == nil {
			busy, err = e.landBusy(ctx, tx, b.key(), lane)
		}
		return err
	}); err != nil {
		return runner.TrainLeaseResponse{}, err
	} else if busy {
		return runner.TrainLeaseResponse{LaneBusy: true, RefusedReason: "another landing has the branch"}, nil
	}
	// Read outside the transaction. When GitHub does not say, nothing is pushed: the host asks again.
	now, err := e.readTarget(ctx, b.key(), b.Target)
	if err != nil {
		log.Printf("merge %s: reading %s of %s before the push: %v", train, b.Target, b.Repo, err)
		return runner.TrainLeaseResponse{LaneBusy: true, RefusedReason: "GitHub does not say where the branch is"}, nil
	}
	if now.BaseSHA != req.Base {
		return runner.TrainLeaseResponse{RefusedReason: fmt.Sprintf("base moved: %s is at %s, and the merge is on %s", b.Target, shortSha(now.BaseSHA), shortSha(req.Base))}, nil
	}
	var out runner.TrainLeaseResponse
	var lease string
	refuse := func(why string) error { out.RefusedReason = why; return nil }
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		lane, err := e.mergeLane(ctx, tx, b.key())
		if err != nil {
			return err
		}
		var state, phase, host, container, command string
		var until time.Time
		if err := tx.QueryRow(ctx, `SELECT state, coalesce(release_phase, ''), host, container_id, coalesce(command_id::text, ''), release_until FROM repo_merge_trains WHERE id = $1::uuid FOR UPDATE`, train).
			Scan(&state, &phase, &host, &container, &command, &until); err != nil {
			return err
		}
		if state != "merging" || phase != "checking" || host != binding.Host || container != req.ContainerID || command != req.CommandID || !e.Now().Before(until) {
			return refuse("this worker does not merge the branch any more")
		}
		var live, fell, stopped bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_credentials WHERE id = $1::uuid AND train_id = $2::uuid AND revoked_at IS NULL AND suspended_at IS NULL AND hard_expires_at > $3)`,
			cred.ID, train, e.Now()).Scan(&live); err != nil {
			return err
		}
		if stopped, err = mergingStopped(ctx, tx, account); err != nil {
			return err
		}
		b, err = readMergeBranch(tx.QueryRow(ctx, `SELECT `+mergeBranchCols+` FROM merge_branches b WHERE b.id = $1 FOR UPDATE`, b.ID))
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT `+branchFell+` FROM merge_branches b WHERE b.id = $1`, b.ID).Scan(&fell); err != nil {
			return err
		}
		passed := !slices.ContainsFunc(req.Checks, func(c runner.GateOutcome) bool { return c.Required && c.Result != runner.GatePass })
		switch {
		case !live:
			return refuse("the worker's login ended")
		case stopped:
			return refuse("merging is switched off")
		case b.State != mergeMerging || b.Train != train:
			return refuse("the branch is not being merged any more")
		case fell:
			return refuse("the approval does not stand any more")
		case len(req.Items) != 1 || req.Items[0].RunID != b.Run || req.Items[0].HeadSHA != b.SHA || req.Items[0].Status != "applied" ||
			req.Items[0].BaseSHA != req.Base || req.Items[0].RebasedSHA != req.Tip:
			return refuse("the result is not the approved commit's merge")
		case !passed:
			return refuse("a required check did not pass")
		}
		if busy, err := e.landBusy(ctx, tx, b.key(), lane); err != nil {
			return err
		} else if busy {
			out.LaneBusy = true
			return refuse("another landing has the branch")
		}
		at := e.Now()
		if err := tx.QueryRow(ctx, `INSERT INTO repo_land_leases (account_id, repo, train_id, acquired_at, expires_at, release_lane) VALUES ($1, $2, $3::uuid, $4, $5, $6) RETURNING id::text`,
			account, b.Repo, train, at, at.Add(containerTrainPushTTL), lane).Scan(&lease); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_phase = 'pushing', base_sha = $2, tip_sha = $3, release_lease = $4::uuid, why = 'push allowed' WHERE id = $1::uuid`, train, req.Base, req.Tip, lease); err != nil {
			return err
		}
		var url string
		var wait time.Duration
		if req.Deploy != nil {
			url, wait = req.Deploy.VersionURL, min(req.Deploy.Timeout, runner.MaxDeployTimeout)
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_branches SET base_sha = $2, deploy_url = $3, deploy_seconds = $4 WHERE id = $1`, b.ID, req.Base, url, int(max(wait, 0)/time.Second)); err != nil {
			return err
		}
		return e.auditMerge(ctx, tx, account, "merges.push_allowed", b.Repo, map[string]any{"branch": b.ID, "base": req.Base, "merge": req.Tip, "host": host})
	})
	if err != nil || out.RefusedReason != "" {
		return out, err
	}
	tok, gw, err := e.RunCreds.MintGateway(ctx, root, binding, runcreds.GatewaySpec{Routes: []string{gatewayauth.RouteGit, gatewayauth.RouteLand}, TTL: containerTrainPushTTL})
	if err != nil {
		return runner.TrainLeaseResponse{}, err // the lease stays: the host's answer or its silence has GitHub read
	}
	return runner.TrainLeaseResponse{Acquired: true, LeaseID: lease, PushGatewayToken: tok.Reveal(), ExpiresAt: gw.ExpiresAt}, nil
}

type mergeTrain struct{ id, phase, base, tip, lease string }

// finishMerge follows the host command c of a merge to its end. ok is false when c is not one's.
func (e *Engine) finishMerge(ctx context.Context, c fleet.Command, res hostclient.CommandResult) (ok bool, err error) {
	var branch int64
	err = e.p.QueryRow(ctx, `SELECT merge_branch_id FROM repo_merge_trains WHERE command_id = $1::uuid AND merge_branch_id IS NOT NULL`, c.ID).Scan(&branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || c.Status != hostclient.CommandSucceeded && c.Status != hostclient.CommandFailed && c.Status != hostclient.CommandExpired {
		return true, err
	}
	var tr *runner.ContainerTrainResult
	if c.Status == hostclient.CommandSucceeded && res.RunContainer != nil {
		tr = res.RunContainer.Train
	}
	var b mergeBranch
	var merged bool
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		t, err := lockMerge(ctx, tx, `command_id = $1::uuid`, c.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // followed already
		}
		if err != nil {
			return err
		}
		if b, err = readMergeBranch(tx.QueryRow(ctx, `SELECT `+mergeBranchCols+` FROM merge_branches b WHERE b.id = $1 FOR UPDATE`, branch)); err != nil {
			return err
		}
		switch t.phase {
		case "watching":
			return e.deployLooked(ctx, tx, b, t, tr, c.Error)
		case "uncertain":
			return nil // only GitHub settles it
		case "pushing":
			if tr == nil || tr.Outcome != runner.TrainOutcomePushed || tr.LeaseID != t.lease || tr.Base != t.base || tr.Tip != t.tip {
				why := "nobody heard how its push ended"
				if tr != nil && tr.Detail != "" {
					why += ": " + tr.Detail
				}
				return e.mergeUnclear(ctx, tx, b, t, why)
			}
			merged = true
			return e.mergedAt(ctx, tx, b, t, t.tip, "")
		}
		return e.mergeEnded(ctx, tx, b, t, tr, c.Error)
	})
	if err != nil {
		return true, err
	}
	e.afterMerge(ctx, b, merged)
	return true, nil
}

func lockMerge(ctx context.Context, tx pgx.Tx, where string, args ...any) (t mergeTrain, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text, release_phase, base_sha, tip_sha, coalesce(release_lease::text, '') FROM repo_merge_trains WHERE state = 'merging' AND `+where+` FOR UPDATE`, args...).
		Scan(&t.id, &t.phase, &t.base, &t.tip, &t.lease)
	return t, err
}

// over ends t: its logins end with it (a trigger of the table), and its lease.
func (t mergeTrain) over(ctx context.Context, tx pgx.Tx, state, why string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at = $2 WHERE train_id = $1::uuid AND released_at IS NULL`, t.id, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = $2, release_phase = NULL, why = $3, ended_at = $4 WHERE id = $1::uuid`, t.id, state, why, now)
	return err
}

// mergeEnded is what becomes of a branch whose merge ended before it could push.
func (e *Engine) mergeEnded(ctx context.Context, tx pgx.Tx, b mergeBranch, t mergeTrain, tr *runner.ContainerTrainResult, failure string) error {
	now := e.Now()
	if tr == nil {
		tr = &runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Detail: cmp.Or(strings.TrimSpace(failure), "the computer that merged it did not answer")}
	}
	why := cmp.Or(strings.TrimSpace(tr.Detail), tr.Outcome)
	var item runner.ContainerTrainItemResult
	if len(tr.Items) == 1 {
		item = tr.Items[0]
	}
	if tr.Outcome == runner.TrainOutcomeNotRun && item.Status == runner.PlanOnMain && commitRe.MatchString(tr.Base) {
		return e.mergedAt(ctx, tx, b, t, tr.Base, b.Target+" had it already")
	}
	if err := t.over(ctx, tx, "unmerged", why, now); err != nil {
		return err
	}
	stuck := false
	agentReason := ""
	switch tr.Outcome {
	case runner.TrainOutcomeConflict:
		stuck, agentReason, why = true, agentReasonConflict, "It conflicts with "+b.Target+" in "+listOf(item.ConflictFiles, 10)+"."
	case runner.TrainOutcomeChecksFailed:
		why += failingOutput(tr.Checks)
		if stuck = trainCulprit(tr); !stuck { // the target fails the check without it, or nobody could tell
			return b.again(ctx, tx, why, now)
		}
		agentReason = agentReasonChecksFailed
	case runner.TrainOutcomePolicyMismatch:
		stuck = true
	case runner.TrainOutcomeBaseMoved, runner.TrainOutcomeLaneTimeout: // costs it no try
		return b.movedUnder(ctx, tx, now)
	default:
		return b.again(ctx, tx, why, now)
	}
	var carries bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_branches WHERE carried_by = $1)`, b.ID).Scan(&carries); err != nil {
		return err
	}
	if stuck && agentReason != "" && !carries && e.ContainerRuntime && b.AgentTries < mergeAgentTries {
		_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'agent', train_id = NULL, agent_run_id = NULL, agent_reason = $2, detail = $3, files = $4, next_try = NULL, updated_at = $5 WHERE id = $1`,
			b.ID, agentReason, why, notNil(item.ConflictFiles), now)
		return err
	}
	if stuck && carries {
		if err := dropBranches(ctx, tx, now, mergeRemoved, "Combined branch could not be merged: "+why, "id = $4", b.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'stuck', carried_by = NULL, detail = $2, files = $3, updated_at = $4 WHERE carried_by = $1`,
			b.ID, why, notNil(item.ConflictFiles), now)
		return err
	}
	state := mergeWaiting
	if stuck {
		state = mergeStuck
	}
	_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = $2, train_id = NULL, detail = $3, files = $4, updated_at = $5 WHERE id = $1`,
		b.ID, state, why, notNil(item.ConflictFiles), now)
	return err
}

// movedUnder puts b back in line after its target moved under its merge, or stayed busy. What pushes to the target by
// itself is in no line, so this can go on: the page counts it, and tellMerges tells somebody after mergeMoves.
func (b mergeBranch) movedUnder(ctx context.Context, tx pgx.Tx, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'waiting', train_id = NULL, moves = moves + 1, asked_at = $2, updated_at = $2, files = '{}', detail = '' WHERE id = $1`, b.ID, now)
	return err
}

// again puts b back in line after a try that came to no result, a while later each time, and after the last leaves it
// to somebody.
func (b mergeBranch) again(ctx context.Context, tx pgx.Tx, why string, now time.Time) error {
	tries, state := b.Tries+1, mergeWaiting
	if tries >= mergeTries {
		state, why = mergeStuck, fmt.Sprintf("It was tried %d times without a result: %s", tries, why)
		var carries bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_branches WHERE carried_by = $1)`, b.ID).Scan(&carries); err != nil {
			return err
		}
		if carries {
			if err := dropBranches(ctx, tx, now, mergeRemoved, "Combined branch could not be merged: "+why, "id = $4", b.ID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'stuck', carried_by = NULL, detail = $2, updated_at = $3 WHERE carried_by = $1`, b.ID, why, now)
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = $2, train_id = NULL, detail = $3, tries = $4, updated_at = $5, asked_at = $5, next_try = $6 WHERE id = $1`,
		b.ID, state, why, tries, now, now.Add(time.Duration(tries)*mergeTryAgain))
	return err
}

// mergeUnclear stops b's project until a fresh read of GitHub says whether the push arrived. No login of the merge can
// push from now on.
func (e *Engine) mergeUnclear(ctx context.Context, tx pgx.Tx, b mergeBranch, t mergeTrain, why string) error {
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE run_credentials SET revoked_at = $2, revoke_reason = 'anomaly' WHERE train_id = $1::uuid AND revoked_at IS NULL`, t.id, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_phase = 'uncertain', why = $2, release_until = $3 WHERE id = $1::uuid`, t.id, why, now.Add(mergeSettle)); err != nil {
		return err
	}
	return b.note(ctx, tx, "It is not clear yet whether it is on "+b.Target+": "+why+". This project waits until GitHub was read again.", now)
}

// settleMerges reads GitHub for each merge whose push is unclear, once nothing of it can still arrive.
func (e *Engine) settleMerges(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT t.id::text, `+mergeBranchCols+` FROM repo_merge_trains t JOIN merge_branches b ON b.id = t.merge_branch_id
		WHERE t.state = 'merging' AND t.release_phase = 'uncertain' AND t.release_until <= $1 ORDER BY t.created_at LIMIT 20`, e.Now())
	if err != nil {
		return err
	}
	type open struct {
		train string
		b     mergeBranch
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (o open, err error) {
		b := &o.b
		return o, row.Scan(&o.train, &b.ID, &b.Account, &b.Run, &b.Repo, &b.Target, &b.SHA, &b.Title, &b.State, &b.Train, &b.Tries, &b.AgentTries, &b.AgentReason)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range list {
		chk, rerr := e.readTarget(ctx, o.b.key(), o.b.Target)
		merged := false
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			t, err := lockMerge(ctx, tx, `id = $1::uuid AND release_phase = 'uncertain'`, o.train)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			var why string
			if err := tx.QueryRow(ctx, `SELECT why FROM repo_merge_trains WHERE id = $1::uuid`, t.id).Scan(&why); err != nil {
				return err
			}
			has := func(sha string) bool {
				return slices.ContainsFunc(chk.History, func(c secretbroker.GitHubCommit) bool { return c.SHA == sha })
			}
			switch {
			case rerr == nil && has(t.tip):
				merged = true
				return e.mergedAt(ctx, tx, o.b, t, t.tip, "")
			case rerr == nil && has(t.base): // the history is read back past the place where the merge would be
				if err := t.over(ctx, tx, "unmerged", "GitHub does not have it", e.Now()); err != nil {
					return err
				}
				return o.b.again(ctx, tx, "Its push did not arrive ("+why+").", e.Now())
			}
			_, err = tx.Exec(ctx, `UPDATE repo_merge_trains SET release_until = $2 WHERE id = $1::uuid`, t.id, e.Now().Add(mergeSettle))
			return err
		})
		if err == nil {
			e.afterMerge(ctx, o.b, merged)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// mergedAt records that sha on the target has b, and every branch that b carries. It writes each run's landing as
// well, which is what everything else that asks about a run's code reads.
func (e *Engine) mergedAt(ctx context.Context, tx pgx.Tx, b mergeBranch, t mergeTrain, sha, note string) error {
	now := e.Now()
	if err := t.over(ctx, tx, "merged", note, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET tip_sha = $2 WHERE id = $1::uuid`, t.id, sha); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'merged', merged_at = $2::timestamptz, merged_sha = $3, detail = $4, files = '{}', updated_at = $2::timestamptz,
			base_sha = $5, deploy_url = s.deploy_url, deploy_seconds = s.deploy_seconds, deploy_until = $2::timestamptz + make_interval(secs => s.deploy_seconds)
		FROM (SELECT deploy_url, deploy_seconds FROM merge_branches WHERE id = $1) s WHERE id = $1 OR carried_by = $1`, b.ID, now, sha, note, t.base); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM merge_bundles WHERE branch_id IN (SELECT id FROM merge_branches WHERE id = $1 OR carried_by = $1)`, b.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE merge_targets SET next_read = $4 WHERE account_id = $1 AND repo = $2 AND branch = $3`, b.Account, b.Repo, b.Target, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH runs AS (
			SELECT b.*, coalesce((SELECT (s.o - 1)::int FROM workflow_versions v, jsonb_array_elements(v.definition->'steps') WITH ORDINALITY s(step, o)
				WHERE v.workflow_id = r.workflow_id AND v.version = r.version AND s.step->>'id' = $4 LIMIT 1), greatest(r.step, 0)) AS step
			FROM merge_branches b JOIN workflow_runs r ON r.id = b.run_id WHERE b.id = $1 OR b.carried_by = $1),
		landed AS (INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, attested, status, base_sha, landed_sha, land_range, branch, pushed, requested_at, started_at, finished_at, detail)
			SELECT account_id, run_id, repo, step, sha, sha, 'landed', $5::text, $3::text, CASE WHEN $5::text <> '' THEN $5::text || '..' || $3::text ELSE '' END, target, $5::text <> '', pushed_at, started_at, $2::timestamptz, 'merged from its pushed branch' FROM runs)
		INSERT INTO workflow_run_events (account_id, run_id, kind, step, at, text)
		SELECT account_id, run_id, 'land_landed', step, $2::timestamptz, 'Merged into ' || target || ' as ' || $3::text || '.' FROM runs`, b.ID, now, sha, LandStepID, t.base)
	return err
}

// afterMerge does what follows a merge's end, with nothing held: the next one starts, the runs that wait for this
// one's start, and the other runs on the repository hear that its branch moved.
func (e *Engine) afterMerge(ctx context.Context, b mergeBranch, merged bool) {
	if b.ID == 0 {
		return
	}
	if merged {
		var host, repo, base, landed string
		if err := e.p.QueryRow(ctx, `SELECT r.host, r.repo, b.base_sha, b.merged_sha FROM merge_branches b JOIN workflow_runs r ON r.id = b.run_id WHERE b.id = $1`, b.ID).Scan(&host, &repo, &base, &landed); err == nil {
			e.tellSiblingsBestEffort(ctx, landNotice{account: b.Account, runID: b.Run, title: b.Title, repo: repo, host: host, base: base, landed: landed, filesUnknown: true})
		}
		e.afterCommit(ctx, e.reconcileDependenciesBestEffort)
	}
	if err := errors.Join(e.reconcileMergeAgents(ctx), e.startMerge(ctx, b.key()), e.tellMerges(ctx)); err != nil && ctx.Err() == nil {
		log.Printf("after the merge of branch %d: %v", b.ID, err)
	}
}
