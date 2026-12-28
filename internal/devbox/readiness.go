package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

var (
	// ErrDevboxNotFound is returned when no devbox in the account matches the given id or host name.
	ErrDevboxNotFound = errors.New("devbox not found")
	// ErrDevboxNotActive is returned when an operation requires an active (non-deleted/failed) devbox.
	ErrDevboxNotActive = errors.New("devbox is not active")
)

const (
	// readinessRecheckEvery bounds how often a failing verifying box queues a fresh readiness check.
	readinessRecheckEvery = 30 * time.Second
	// ensureRepoRetryAfter bounds how long to wait before retrying a failed devbox_ensure_repo command.
	ensureRepoRetryAfter = 60 * time.Second
	// devboxCommandTTL is the expiry window for devbox_sync_ssh / devbox_ensure_repo / devbox_check_readiness.
	devboxCommandTTL = 5 * time.Minute
)

// AddRepoResult reports the merged repository list and the queued devbox_ensure_repo command ID
// (empty when the box is not yet connected, in which case the reconciler queues cloning on connect).
type AddRepoResult struct {
	DevboxID  string     `json:"devboxId"`
	HostName  string     `json:"hostName"`
	Repo      string     `json:"repo"`
	Directory string     `json:"directory,omitempty"`
	CommandID string     `json:"commandId,omitempty"`
	Repos     []RepoSpec `json:"repos"`
}

// AddRepo adds a repository to an active devbox (id or host name) and, if the host is already
// connected, queues devbox_ensure_repo immediately so it clones and registers with Paseo.
func (r *Reconciler) AddRepo(ctx context.Context, accountID int64, idOrHost string, spec RepoSpec) (AddRepoResult, error) {
	norm, err := NormalizeRepoSpec(spec)
	if err != nil {
		return AddRepoResult{}, err
	}
	now := r.now()
	var res AddRepoResult
	err = pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		id, hostName, state, existing, err := lookupDevboxTx(ctx, tx, accountID, idOrHost)
		if err != nil {
			return err
		}
		if state == "deleted" || state == "failed" || state == "wiping" || state == "deleting" {
			return ErrDevboxNotActive
		}
		merged, err := NormalizeRepoSpecs(append(existing, norm))
		if err != nil {
			return err
		}
		rawRepos, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET repos = $2 WHERE id = $1`, id, rawRepos); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now, AccountID: audit.AccountID(accountID), Action: "devbox.add_repo", ObjectType: "devbox", ObjectID: id,
			Summary: map[string]any{"host": hostName, "repository": norm.Repo},
		}); err != nil {
			return err
		}
		res = AddRepoResult{
			DevboxID:  id,
			HostName:  hostName,
			Repo:      norm.Repo,
			Directory: norm.Directory,
			Repos:     merged,
		}
		if state == "verifying" || state == "ready" || state == "draining" {
			args, err := json.Marshal(hostclient.DevboxEnsureRepoArgs{Repo: norm.Repo, Directory: norm.Directory})
			if err != nil {
				return err
			}
			cmd, err := fleet.EnqueueTx(ctx, tx, hostName, hostclient.DevboxEnsureRepoKind, args, devboxCommandTTL, now)
			if err != nil {
				return err
			}
			res.CommandID = cmd.ID
		}
		return nil
	})
	return res, err
}

// RequestVerify marks an active devbox (verifying or ready) for an immediate readiness re-check
// and runs one verification pass right away.
func (r *Reconciler) RequestVerify(ctx context.Context, accountID int64, idOrHost string) (Instance, error) {
	now := r.now()
	var id string
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		devID, _, state, _, err := lookupDevboxTx(ctx, tx, accountID, idOrHost)
		if err != nil {
			return err
		}
		if state != "verifying" && state != "ready" {
			return ErrDevboxNotActive
		}
		id = devID
		_, err = tx.Exec(ctx, `UPDATE devbox_instances
			SET verify_requested_at = $2, readiness_command_id = ''
			WHERE id = $1`, devID, now)
		return err
	})
	if err != nil {
		return Instance{}, err
	}
	if err := r.processVerifications(ctx, now); err != nil && ctx.Err() == nil {
		log.Printf("devbox verify %s: %v", idOrHost, err)
	}
	var inst Instance
	err = r.DB.QueryRow(ctx, `SELECT id::text, account_id, host_name, runtime, pool, provider, provider_instance_id, provider_ip,
		hourly_usd, monthly_usd, state, created_at, hard_expires_at, spend_cap_usd
		FROM devbox_instances WHERE id = $1`, id).Scan(
		&inst.ID, &inst.AccountID, &inst.HostName, &inst.Runtime, &inst.Pool, &inst.Provider, &inst.ProviderInstanceID, &inst.ProviderIP,
		&inst.HourlyUSD, &inst.MonthlyUSD, &inst.State, &inst.CreatedAt, &inst.HardExpiresAt, &inst.SpendCapUSD)
	return inst, err
}

func lookupDevboxTx(ctx context.Context, tx pgx.Tx, accountID int64, idOrHost string) (id, hostName, state string, repos []RepoSpec, err error) {
	idOrHost = strings.TrimSpace(idOrHost)
	if idOrHost == "" {
		return "", "", "", nil, ErrDevboxNotFound
	}
	var rawRepos []byte
	if isUUID(idOrHost) {
		err = tx.QueryRow(ctx, `SELECT id::text, host_name, state, repos
			FROM devbox_instances WHERE id = $1 AND account_id = $2 FOR UPDATE`, idOrHost, accountID).
			Scan(&id, &hostName, &state, &rawRepos)
	} else {
		err = tx.QueryRow(ctx, `SELECT id::text, host_name, state, repos
			FROM devbox_instances WHERE host_name = $1 AND account_id = $2 FOR UPDATE`, idOrHost, accountID).
			Scan(&id, &hostName, &state, &rawRepos)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", nil, ErrDevboxNotFound
	}
	if err != nil {
		return "", "", "", nil, err
	}
	_ = json.Unmarshal(rawRepos, &repos)
	return id, hostName, state, repos, nil
}

// fleetAuthorizedKeys combines configured server-level SSH authorized keys with the SSH user
// public keys reported by all non-ephemeral, non-archived fleet hosts in accountID.
func (r *Reconciler) fleetAuthorizedKeys(ctx context.Context, accountID int64) ([]string, error) {
	var keys []string
	for _, k := range r.SSHAuthorizedKeys {
		if norm, _, err := hostclient.NormalizeSSHPublicKey(k); err == nil && !slices.Contains(keys, norm) {
			keys = append(keys, norm)
		}
	}
	rows, err := r.DB.Query(ctx, `SELECT h.ssh_public_key
		FROM host_keys k JOIN hosts h ON h.name = k.host
		WHERE k.account_id = $1 AND NOT h.ephemeral AND h.archived_at IS NULL AND h.ssh_public_key <> ''
		ORDER BY h.name`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if norm, _, err := hostclient.NormalizeSSHPublicKey(raw); err == nil && !slices.Contains(keys, norm) {
			keys = append(keys, norm)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(keys)
	return keys, nil
}

type verifyRow struct {
	id                 string
	accountID          int64
	hostName           string
	runtime            string
	pool               string
	state              string
	step               string
	repos              []RepoSpec
	sshHostKey         string
	sshSyncedAt        *time.Time
	readinessCheckedAt *time.Time
	readinessCmdID     string
	verifyRequestedAt  *time.Time
}

// processVerifications drives the automatic readiness gate for every devbox in state 'verifying'
// (and any 'ready' box with an explicit verify_requested_at): syncing SSH trust material, ensuring
// requested repositories are cloned and registered, queuing devbox_check_readiness, evaluating
// host + server-side checks, and promoting to 'ready' only when every check passes.
func (r *Reconciler) processVerifications(ctx context.Context, now time.Time) error {
	rows, err := r.DB.Query(ctx, `SELECT id::text, account_id, host_name, runtime, pool, state, step, repos,
		ssh_host_key, ssh_authorized_keys_synced_at, readiness_checked_at, readiness_command_id, verify_requested_at
		FROM devbox_instances
		WHERE state = 'verifying' OR (state = 'ready' AND verify_requested_at IS NOT NULL)
		ORDER BY created_at`)
	if err != nil {
		return err
	}
	var list []verifyRow
	for rows.Next() {
		var v verifyRow
		var rawRepos []byte
		if err := rows.Scan(&v.id, &v.accountID, &v.hostName, &v.runtime, &v.pool, &v.state, &v.step, &rawRepos,
			&v.sshHostKey, &v.sshSyncedAt, &v.readinessCheckedAt, &v.readinessCmdID, &v.verifyRequestedAt); err != nil {
			rows.Close()
			return err
		}
		_ = json.Unmarshal(rawRepos, &v.repos)
		list = append(list, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, v := range list {
		if err := r.verifyOne(ctx, v, now); err != nil && ctx.Err() == nil {
			errs = append(errs, fmt.Errorf("verify %s: %w", v.hostName, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) verifyOne(ctx context.Context, v verifyRow, now time.Time) error {
	// Only act while the host has an online stream (and Paseo connected for V1/both runtimes).
	var streamOnline, connected bool
	var hostSSHKey, hostSSHFP, paseoVersion, dockerVersion, hostPool string
	var capacityAt *time.Time
	var providersRaw []byte
	err := r.DB.QueryRow(ctx, `SELECT stream_id IS NOT NULL AND last_seen > $2,
		stream_id IS NOT NULL AND connected AND last_seen > $2,
		ssh_host_key, ssh_fingerprint, providers, paseo_version, docker_version, capacity_at, pool
		FROM hosts WHERE name = $1`, v.hostName, now.Add(-time.Minute)).
		Scan(&streamOnline, &connected, &hostSSHKey, &hostSSHFP, &providersRaw, &paseoVersion, &dockerVersion, &capacityAt, &hostPool)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Backfill SSH host key from authenticated host report on legacy devboxes that lack a Rescue-pinned key.
	if v.sshHostKey == "" && hostSSHKey != "" {
		if _, err := r.DB.Exec(ctx, `UPDATE devbox_instances
			SET ssh_host_key = $2, ssh_fingerprint = $3
			WHERE id = $1 AND ssh_host_key = ''`, v.id, hostSSHKey, hostSSHFP); err != nil {
			return err
		}
		v.sshHostKey = hostSSHKey
	}

	if v.runtime == RuntimeContainer {
		if !streamOnline {
			return nil
		}
		if v.sshSyncedAt == nil || v.verifyRequestedAt != nil {
			authKeys, err := r.fleetAuthorizedKeys(ctx, v.accountID)
			if err != nil {
				return err
			}
			if len(authKeys) > 0 {
				busy, err := r.reconcileSyncSSH(ctx, v, authKeys, now)
				if err != nil {
					return err
				}
				if busy {
					return nil
				}
			}
		}
		rep := containerReadinessReport(streamOnline, dockerVersion, capacityAt, v.pool, hostPool, now)
		return r.recordReadiness(ctx, v.id, rep, "", true, now)
	}

	if !connected {
		return nil
	}

	// 1. Ensure fleet SSH authorized_keys are synced on the box (especially important for legacy boxes
	// or when new fleet hosts exist).
	inFlightSetup := false
	if v.sshSyncedAt == nil || v.verifyRequestedAt != nil {
		authKeys, err := r.fleetAuthorizedKeys(ctx, v.accountID)
		if err != nil {
			return err
		}
		if len(authKeys) > 0 {
			busy, err := r.reconcileSyncSSH(ctx, v, authKeys, now)
			if err != nil {
				return err
			}
			inFlightSetup = inFlightSetup || busy
		}
	}

	// 2. Ensure every requested repository is cloned and reported in host_repositories.
	reportedDirs, err := r.hostReportedRepos(ctx, v.hostName)
	if err != nil {
		return err
	}
	repoBusy, repoErr, err := r.reconcileRequestedRepos(ctx, v, reportedDirs, now)
	if err != nil {
		return err
	}
	if repoBusy {
		inFlightSetup = true
	}
	if repoErr != "" {
		// Surface clone/fetch failure immediately while waiting for retry.
		rep := hostclient.ReadinessReport{
			OK:        false,
			CheckedAt: now,
			Checks: []hostclient.ReadinessCheck{
				{Name: "repositories", OK: false, Error: repoErr},
			},
			Summary: "repositories: " + repoErr,
		}
		_ = r.recordReadiness(ctx, v.id, rep, "", false, now)
	}
	if inFlightSetup {
		return nil
	}

	// 3. Reconcile devbox_check_readiness command.
	cmd, found, err := r.latestDevboxCommand(ctx, v.hostName, hostclient.DevboxCheckReadinessKind)
	if err != nil {
		return err
	}
	if found && !cmd.Finished() {
		return nil // check is currently running
	}

	// Process a newly finished readiness command.
	if found && cmd.ID != v.readinessCmdID && (v.verifyRequestedAt == nil || !cmd.CreatedAt.Before(*v.verifyRequestedAt)) {
		var rep hostclient.ReadinessReport
		if cmd.Status == hostclient.CommandSucceeded {
			var cr hostclient.CommandResult
			if err := json.Unmarshal(cmd.Result, &cr); err == nil && cr.Readiness != nil {
				rep = *cr.Readiness
			} else {
				rep = hostclient.ReadinessReport{
					OK:        false,
					CheckedAt: now,
					Checks:    []hostclient.ReadinessCheck{{Name: "readiness", OK: false, Error: "unreadable readiness report from host"}},
					Summary:   "readiness: unreadable readiness report from host",
				}
			}
		} else {
			why := cmd.Error
			if why == "" {
				why = "readiness check " + cmd.Status
			}
			rep = hostclient.ReadinessReport{
				OK:        false,
				CheckedAt: now,
				Checks:    []hostclient.ReadinessCheck{{Name: "readiness", OK: false, Error: why}},
				Summary:   "readiness: " + why,
			}
		}
		// Apply server-side checks (hosts.providers + host_repositories + online + catalog drift).
		drift, err := r.modelCatalogDrift(ctx, v.accountID, v.hostName, hostclient.DefaultDevboxProviders, now)
		if err != nil {
			return err
		}
		lostGroups, err := r.unservedModelGroups(ctx, v.accountID, v.hostName, hostclient.DefaultDevboxProviders, now)
		if err != nil {
			return err
		}
		rep = applyServerReadinessChecks(rep, serverReadiness{
			connected: connected, paseoVersion: paseoVersion, providersRaw: providersRaw,
			wantRepos: v.repos, reportedDirs: reportedDirs, drift: drift, lostGroups: lostGroups,
			requireContainer: v.runtime == RuntimeBoth, dockerVersion: dockerVersion,
			capacityAt: capacityAt, wantPool: v.pool, hostPool: hostPool,
		}, now)
		return r.recordReadiness(ctx, v.id, rep, cmd.ID, true, now)
	}

	// Queue a fresh readiness check if never checked, explicitly requested, or past the recheck interval.
	needCheck := v.verifyRequestedAt != nil || v.readinessCheckedAt == nil || now.Sub(*v.readinessCheckedAt) >= readinessRecheckEvery
	if !needCheck {
		return nil
	}
	reqRepos := make([]hostclient.DevboxReadinessRepo, 0, len(v.repos))
	for _, rs := range v.repos {
		reqRepos = append(reqRepos, hostclient.DevboxReadinessRepo{Repo: rs.Repo, Directory: rs.Directory})
	}
	args, err := json.Marshal(hostclient.DevboxCheckReadinessArgs{Repos: reqRepos})
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		if _, err := fleet.EnqueueTx(ctx, tx, v.hostName, hostclient.DevboxCheckReadinessKind, args, devboxCommandTTL, now); err != nil {
			return err
		}
		if v.state == "verifying" && v.step != StepVerify {
			_, err := tx.Exec(ctx, `WITH s AS (
					UPDATE devbox_instances SET step = $2, step_at = $3
					WHERE id = $1 AND state = 'verifying'
					RETURNING id, account_id, state)
				INSERT INTO devbox_instance_events (instance_id, account_id, at, state, step, detail)
				SELECT id, account_id, $3, state, $2, 'running readiness checks' FROM s`, v.id, StepVerify, now)
			return err
		}
		return nil
	})
}

func (r *Reconciler) reconcileSyncSSH(ctx context.Context, v verifyRow, authKeys []string, now time.Time) (inFlight bool, err error) {
	cmd, found, err := r.latestDevboxCommand(ctx, v.hostName, hostclient.DevboxSyncSSHKind)
	if err != nil {
		return false, err
	}
	if found && !cmd.Finished() {
		return true, nil
	}
	if found && cmd.Status == hostclient.CommandSucceeded && (v.verifyRequestedAt == nil || !cmd.CreatedAt.Before(*v.verifyRequestedAt)) {
		var cr hostclient.CommandResult
		_ = json.Unmarshal(cmd.Result, &cr)
		_, err = r.DB.Exec(ctx, `UPDATE devbox_instances
			SET ssh_authorized_keys_synced_at = $2,
			    ssh_host_key = CASE WHEN ssh_host_key = '' AND $3 <> '' THEN $3 ELSE ssh_host_key END,
			    ssh_fingerprint = CASE WHEN ssh_fingerprint = '' AND $4 <> '' THEN $4 ELSE ssh_fingerprint END
			WHERE id = $1`, v.id, now, cr.SSHHostKey, cr.SSHFingerprint)
		return false, err
	}
	if found && cmd.Finished() && now.Sub(cmd.FinishedAt) < ensureRepoRetryAfter && (v.verifyRequestedAt == nil || !cmd.CreatedAt.Before(*v.verifyRequestedAt)) {
		return false, nil
	}
	args, err := json.Marshal(hostclient.DevboxSyncSSHArgs{AuthorizedKeys: authKeys})
	if err != nil {
		return false, err
	}
	err = pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		_, err := fleet.EnqueueTx(ctx, tx, v.hostName, hostclient.DevboxSyncSSHKind, args, devboxCommandTTL, now)
		return err
	})
	return err == nil, err
}

func (r *Reconciler) reconcileRequestedRepos(ctx context.Context, v verifyRow, reportedDirs []string, now time.Time) (inFlight bool, lastErr string, err error) {
	if len(v.repos) == 0 {
		return false, "", nil
	}
	var missing []RepoSpec
	for _, spec := range v.repos {
		matched := false
		for _, rep := range reportedDirs {
			if repoMatchesReported(spec, rep) {
				matched = true
				break
			}
		}
		if !matched {
			missing = append(missing, spec)
		}
	}
	if len(missing) == 0 {
		return false, "", nil
	}

	// Check recent devbox_ensure_repo commands for this host.
	rows, err := r.DB.Query(ctx, `SELECT id::text, args, status, error, created_at, finished_at
		FROM commands
		WHERE host = $1 AND kind = $2
		ORDER BY created_at DESC LIMIT 30`, v.hostName, hostclient.DevboxEnsureRepoKind)
	if err != nil {
		return false, "", err
	}
	type repoCmd struct {
		args       hostclient.DevboxEnsureRepoArgs
		status     string
		errText    string
		createdAt  time.Time
		finishedAt *time.Time
	}
	var cmds []repoCmd
	for rows.Next() {
		var id, status, errText string
		var rawArgs []byte
		var createdAt time.Time
		var finishedAt *time.Time
		if err := rows.Scan(&id, &rawArgs, &status, &errText, &createdAt, &finishedAt); err != nil {
			rows.Close()
			return false, "", err
		}
		var a hostclient.DevboxEnsureRepoArgs
		_ = json.Unmarshal(rawArgs, &a)
		cmds = append(cmds, repoCmd{args: a, status: status, errText: errText, createdAt: createdAt, finishedAt: finishedAt})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, "", err
	}

	var toEnqueue []RepoSpec
	var failMsgs []string
	for _, spec := range missing {
		var latest *repoCmd
		for i := range cmds {
			if strings.EqualFold(cmds[i].args.Repo, spec.Repo) && cmds[i].args.Directory == spec.Directory {
				latest = &cmds[i]
				break
			}
		}
		if latest != nil {
			if latest.status == hostclient.CommandQueued || latest.status == hostclient.CommandSent || latest.status == hostclient.CommandRunning {
				inFlight = true
				continue
			}
			if latest.status == hostclient.CommandSucceeded && latest.finishedAt != nil && now.Sub(*latest.finishedAt) < 15*time.Second {
				// Just finished cloning: give the host's report a moment to land in host_repositories.
				inFlight = true
				continue
			}
			if (latest.status == hostclient.CommandFailed || latest.status == hostclient.CommandExpired) &&
				latest.finishedAt != nil && now.Sub(*latest.finishedAt) < ensureRepoRetryAfter &&
				(v.verifyRequestedAt == nil || !latest.createdAt.Before(*v.verifyRequestedAt)) {
				msg := latest.errText
				if msg == "" {
					msg = latest.status
				}
				failMsgs = append(failMsgs, fmt.Sprintf("%s: %s", spec.Repo, msg))
				continue
			}
		}
		toEnqueue = append(toEnqueue, spec)
	}

	if len(toEnqueue) > 0 {
		err = pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
			for _, spec := range toEnqueue {
				args, err := json.Marshal(hostclient.DevboxEnsureRepoArgs{Repo: spec.Repo, Directory: spec.Directory})
				if err != nil {
					return err
				}
				if _, err := fleet.EnqueueTx(ctx, tx, v.hostName, hostclient.DevboxEnsureRepoKind, args, devboxCommandTTL, now); err != nil {
					return err
				}
			}
			if v.state == "verifying" && v.step != StepRepos {
				_, err := tx.Exec(ctx, `WITH s AS (
						UPDATE devbox_instances SET step = $2, step_at = $3
						WHERE id = $1 AND state = 'verifying'
						RETURNING id, account_id, state)
					INSERT INTO devbox_instance_events (instance_id, account_id, at, state, step, detail)
					SELECT id, account_id, $3, state, $2, $4 FROM s`,
					v.id, StepRepos, now, fmt.Sprintf("cloning %d repo(s)", len(toEnqueue)))
				return err
			}
			return nil
		})
		if err != nil {
			return false, "", err
		}
		inFlight = true
	}
	return inFlight, strings.Join(failMsgs, "; "), nil
}

func (r *Reconciler) hostReportedRepos(ctx context.Context, hostName string) ([]string, error) {
	rows, err := r.DB.Query(ctx, `SELECT DISTINCT directory FROM host_repositories WHERE host = $1 ORDER BY directory`, hostName)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (r *Reconciler) latestDevboxCommand(ctx context.Context, hostName, kind string) (fleet.Command, bool, error) {
	var c fleet.Command
	var result []byte
	var sent, started, finished *time.Time
	err := r.DB.QueryRow(ctx, `SELECT id::text, host, kind, args, status, result, error, attempts,
		created_at, expires_at, sent_at, started_at, finished_at, idempotency_key
		FROM commands
		WHERE host = $1 AND kind = $2
		ORDER BY created_at DESC LIMIT 1`, hostName, kind).Scan(
		&c.ID, &c.Host, &c.Kind, &c.Args, &c.Status, &result, &c.Error, &c.Attempts,
		&c.CreatedAt, &c.ExpiresAt, &sent, &started, &finished, &c.IdempotencyKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return fleet.Command{}, false, nil
	}
	if err != nil {
		return fleet.Command{}, false, err
	}
	if result != nil {
		c.Result = result
	}
	if sent != nil {
		c.SentAt = sent.UTC()
	}
	if started != nil {
		c.StartedAt = started.UTC()
	}
	if finished != nil {
		c.FinishedAt = finished.UTC()
	}
	return c, true, nil
}

// modelCatalogDrift lists the (provider, model, thinking) pairs, among providers, that an enabled
// model group member of the account names and a permanent (non-ephemeral, unarchived) host of the
// account offers, but hostName does not. Only permanent hosts that could take a hire now count:
// online (a stream, connected to Paseo, seen in the last minute, as verifyOne asks of the box),
// since hosts.providers keeps an offline host's last catalog and eligibility refuses it anyway.
// It is the same test eligibility applies ("Model or thinking unavailable"): the box refuses hires
// that name such a pair, and the queue sends it no run that needs one. The box is still useful for
// the rest, so drift is noted on its report; only an unserved group blocks it (unservedModelGroups).
// Each pair reads "provider model (thinking)", or "provider model" without a thinking level.
func (r *Reconciler) modelCatalogDrift(ctx context.Context, accountID int64, hostName string, providers []string, now time.Time) ([]string, error) {
	rows, err := r.DB.Query(ctx, `WITH wanted AS (
			SELECT DISTINCT m.provider, m.model, m.thinking
			FROM model_group_members m
			WHERE m.account_id = $1 AND m.enabled AND m.provider = ANY($3)
		)
		SELECT w.provider, w.model, w.thinking FROM wanted w
		WHERE EXISTS (
				SELECT 1 FROM provider_models p
				JOIN hosts h ON h.name = p.host
				JOIN host_keys k ON k.host = h.name
				WHERE k.account_id = $1 AND NOT h.ephemeral AND h.archived_at IS NULL AND h.name <> $2
				  AND h.stream_id IS NOT NULL AND h.connected AND h.last_seen > $4
				  AND p.provider = w.provider AND p.id = w.model
				  AND ((cardinality(p.thinking) = 0 AND w.thinking = '') OR w.thinking = ANY(p.thinking)))
		  AND NOT EXISTS (
				SELECT 1 FROM provider_models p
				WHERE p.host = $2 AND p.provider = w.provider AND p.id = w.model
				  AND ((cardinality(p.thinking) = 0 AND w.thinking = '') OR w.thinking = ANY(p.thinking)))
		ORDER BY 1, 2, 3`, accountID, hostName, providers, now.Add(-time.Minute))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var provider, model, thinking string
		if err := rows.Scan(&provider, &model, &thinking); err != nil {
			return nil, err
		}
		pair := provider + " " + model
		if thinking != "" {
			pair += " (" + thinking + ")"
		}
		out = append(out, pair)
	}
	return out, rows.Err()
}

// unservedModelGroups names the account's enabled model groups that the permanent hosts online now
// serve and hostName does not: it offers none of the group's enabled members, so every hire from
// the group would fail there. Only a group with a member of one of providers, which every box must
// have, counts.
func (r *Reconciler) unservedModelGroups(ctx context.Context, accountID int64, hostName string, providers []string, now time.Time) ([]string, error) {
	rows, err := r.DB.Query(ctx, `WITH offered AS (
			SELECT DISTINCT m.group_id, p.host = $2 AS here, m.provider = ANY($4) AS required
			FROM model_group_members m
			JOIN provider_models p ON p.provider = m.provider AND p.id = m.model
			  AND ((cardinality(p.thinking) = 0 AND m.thinking = '') OR m.thinking = ANY(p.thinking))
			JOIN hosts h ON h.name = p.host
			JOIN host_keys k ON k.host = h.name
			WHERE m.account_id = $1 AND m.enabled AND k.account_id = $1
			  AND (h.name = $2 OR (NOT h.ephemeral AND h.archived_at IS NULL
			       AND h.stream_id IS NOT NULL AND h.connected AND h.last_seen > $3)))
		SELECT g.name FROM model_groups g
		WHERE g.account_id = $1 AND EXISTS (SELECT 1 FROM offered o WHERE o.group_id = g.id AND NOT o.here AND o.required)
		  AND NOT EXISTS (SELECT 1 FROM offered o WHERE o.group_id = g.id AND o.here)
		ORDER BY g.name`, accountID, hostName, now.Add(-time.Minute), providers)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// serverReadiness is what Intelligence's own database says about a box, for
// applyServerReadinessChecks.
type serverReadiness struct {
	connected        bool
	paseoVersion     string // hosts.paseo_version; empty when not reported yet
	providersRaw     []byte
	wantRepos        []RepoSpec
	reportedDirs     []string
	drift            []string // modelCatalogDrift
	lostGroups       []string // unservedModelGroups
	requireContainer bool
	dockerVersion    string
	capacityAt       *time.Time
	wantPool         string
	hostPool         string
}

func containerReadinessReport(streamOnline bool, dockerVersion string, capacityAt *time.Time, wantPool, hostPool string, now time.Time) hostclient.ReadinessReport {
	checks := []hostclient.ReadinessCheck{
		{Name: "stream", OK: streamOnline},
		{Name: "docker", OK: dockerVersion != "", Detail: dockerVersion},
		{Name: "capacity", OK: capacityAt != nil},
	}
	if !streamOnline {
		checks[0].Error = "host stream is offline"
	}
	if dockerVersion == "" {
		checks[1].Error = "docker engine not reported in host capacity yet"
	}
	if capacityAt == nil {
		checks[2].Error = "host capacity frame not reported yet"
	}
	if wantPool != "" {
		ok := hostPool == wantPool
		ch := hostclient.ReadinessCheck{Name: "pool", OK: ok, Detail: hostPool}
		if !ok {
			ch.Error = fmt.Sprintf("host reported pool %q, want %q", hostPool, wantPool)
		}
		checks = append(checks, ch)
	}
	rep := hostclient.ReadinessReport{OK: true, CheckedAt: now, Checks: checks}
	var failures []string
	for _, ch := range checks {
		if !ch.OK {
			rep.OK = false
			failures = append(failures, ch.Name+": "+ch.Error)
		}
	}
	rep.Summary = strings.Join(failures, "; ")
	return rep
}

// applyServerReadinessChecks cross-checks the host's ReadinessReport against what Intelligence's
// own database currently sees in hosts.connected, hosts.paseo_version, hosts.providers,
// host_repositories and the fleet's model catalog, so a box never becomes ready until workflow
// routing can actually use it.
func applyServerReadinessChecks(rep hostclient.ReadinessReport, s serverReadiness, now time.Time) hostclient.ReadinessReport {
	connected, providersRaw, wantRepos, reportedDirs := s.connected, s.providersRaw, s.wantRepos, s.reportedDirs
	if rep.CheckedAt.IsZero() {
		rep.CheckedAt = now
	}
	setErr := func(name, msg string) {
		for i := range rep.Checks {
			if rep.Checks[i].Name == name {
				rep.Checks[i].OK = false
				if rep.Checks[i].Error == "" {
					rep.Checks[i].Error = msg
				} else if !strings.Contains(rep.Checks[i].Error, msg) {
					rep.Checks[i].Error += "; " + msg
				}
				return
			}
		}
		rep.Checks = append(rep.Checks, hostclient.ReadinessCheck{Name: name, OK: false, Error: msg})
	}

	if !connected {
		setErr("paseo", "host stream is offline or Paseo is disconnected")
	}
	if s.paseoVersion != "" && !hostclient.PaseoVersionAtLeast(s.paseoVersion, hostclient.MinDevboxPaseoVersion) {
		setErr("paseo", fmt.Sprintf("paseo %s is older than the devbox minimum %s (rebuild the devbox image)",
			s.paseoVersion, hostclient.MinDevboxPaseoVersion))
	}

	// Verify hosts.providers in Postgres reports claude and antigravity (with gemini-4-neon).
	var provs []hostclient.Provider
	_ = json.Unmarshal(providersRaw, &provs)
	provByName := map[string]hostclient.Provider{}
	for _, p := range provs {
		provByName[p.Name] = p
	}
	if p, ok := provByName["claude"]; !ok || !p.Available {
		setErr("providers", "claude is not reported available on host")
	}
	if p, ok := provByName["antigravity"]; !ok || !p.Available {
		setErr("providers", "antigravity is not reported available on host")
	} else {
		// Exactly gemini-4-neon with its thinking levels: a daemon that lists only the flat
		// per-level models (gemini-4-neon-high, Paseo before 0.17) refuses hires that name the
		// model and a level, so a prefix match would hide the drift.
		hasNeon := false
		for _, m := range p.Models {
			if m.ID == "gemini-4-neon" && len(m.Thinking) > 0 {
				hasNeon = true
				break
			}
		}
		if !hasNeon {
			setErr("providers", "antigravity model gemini-4-neon with thinking levels is not reported on host")
		}
	}
	if len(s.drift) > 0 {
		note := "model catalog drift: offered on the fleet's permanent hosts but not here: " + strings.Join(s.drift, ", ")
		for i := range rep.Checks {
			if c := &rep.Checks[i]; c.Name == "providers" {
				if c.Detail != "" {
					c.Detail += "; "
				}
				c.Detail += note
			}
		}
	}
	for _, g := range s.lostGroups {
		setErr("providers", "no model of model group "+g+" is offered here, though the fleet's permanent hosts offer one")
	}

	// Verify host_repositories in Postgres reports every requested repo (and at least one repo).
	if len(reportedDirs) == 0 {
		setErr("repositories", "no repositories reported in host_repositories yet")
	} else {
		for _, want := range wantRepos {
			matched := false
			for _, dir := range reportedDirs {
				if repoMatchesReported(want, dir) {
					matched = true
					break
				}
			}
			if !matched {
				target := want.Directory
				if target == "" {
					target = want.Repo
				}
				setErr("repositories", fmt.Sprintf("%s not reported in host_repositories", target))
			}
		}
	}

	if s.requireContainer {
		if s.dockerVersion == "" {
			setErr("docker", "docker engine not reported in host capacity yet")
		}
		if s.capacityAt == nil {
			setErr("capacity", "host capacity frame not reported yet")
		}
		if s.wantPool != "" && s.hostPool != s.wantPool {
			setErr("pool", fmt.Sprintf("host reported pool %q, want %q", s.hostPool, s.wantPool))
		}
	}

	rep.OK = len(rep.Checks) > 0
	var failures []string
	for _, ch := range rep.Checks {
		if !ch.OK {
			rep.OK = false
			why := ch.Error
			if why == "" {
				why = "failed"
			}
			failures = append(failures, ch.Name+": "+why)
		}
	}
	rep.Summary = strings.Join(failures, "; ")
	return rep
}

func (r *Reconciler) recordReadiness(ctx context.Context, id string, rep hostclient.ReadinessReport, cmdID string, clearVerifyReq bool, now time.Time) error {
	raw, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	if rep.OK {
		_, err = r.DB.Exec(ctx, `UPDATE devbox_instances
			SET state = 'ready',
			    ready_at = coalesce(ready_at, $2),
			    last_active_at = $2,
			    last_error = '',
			    readiness_json = $3,
			    readiness_checked_at = $2,
			    readiness_command_id = CASE WHEN $4 <> '' THEN $4 ELSE readiness_command_id END,
			    verify_requested_at = CASE WHEN $5 THEN NULL ELSE verify_requested_at END
			WHERE id = $1 AND state IN ('verifying', 'ready')`,
			id, now, raw, cmdID, clearVerifyReq)
		return err
	}
	errMsg := "readiness failed"
	if rep.Summary != "" {
		errMsg = "readiness failed: " + rep.Summary
	}
	_, err = r.DB.Exec(ctx, `UPDATE devbox_instances
		SET state = 'verifying',
		    last_error = $2,
		    readiness_json = $3,
		    readiness_checked_at = $4,
		    readiness_command_id = CASE WHEN $5 <> '' THEN $5 ELSE readiness_command_id END,
		    verify_requested_at = CASE WHEN $6 THEN NULL ELSE verify_requested_at END
		WHERE id = $1 AND state IN ('verifying', 'ready')`,
		id, truncate([]byte(errMsg), 1000), raw, now, cmdID, clearVerifyReq)
	return err
}
