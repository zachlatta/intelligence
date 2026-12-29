package webtest

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// ReleaseRepo is the repository SeedReleases gives a merge queue.
const ReleaseRepo = "github.com/acme/app"

// SeedReleaseStatus supplies the observation a browser fixture's server would publish with
// the given setup. The browser uses the ordinary account page and its read-only pool.
func SeedReleaseStatus(t *testing.T, d dbtest.DB, status workflow.ReleaseStatus) {
	t.Helper()
	if status.CanConfirm() {
		Exec(t, d, `UPDATE repo_queue_settings SET land_checked_at=now(), land_check='{"ok":true}'
			WHERE repo=$1 AND land_check IS NULL`, ReleaseRepo)
	}
	Exec(t, d, "DELETE FROM merge_queue_release_status WHERE repository=$1", ReleaseRepo)
	Exec(t, d, `INSERT INTO merge_queue_release_status
		(account_id,repository,effective_mode,confirmed,can_confirm,confirm_token,requirements_json,notices_json,
		 signing_host_ready,rules_mismatch,rules_mismatch_reason,login_check_matches,login_check_fresh,observed_at)
		SELECT account_id,repo,$2,$3,$4,$5,$6,$7,false,false,'',land_check IS NOT NULL,land_checked_at IS NOT NULL,now()
		FROM repo_queue_settings WHERE repo=$1`, ReleaseRepo, status.Gate, status.Binding != "" && len(status.Needs) == 0,
		status.CanConfirm(), status.Binding, append([]workflow.ReleaseNeed{}, status.Needs...), append([]string{}, status.Notices...))
}

// SeedReleases gives account a merge queue as /queue shows it, all of it invented: phase is planned (a
// plan, no release) or the phase of the newest release. It returns the title of a change in it.
func SeedReleases(t *testing.T, d dbtest.DB, account int64, phase string) string {
	t.Helper()
	one := func(q string, args ...any) (s string) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	base, tip := strings.Repeat("a1", 20), strings.Repeat("b2", 20)
	mode := "land"
	if phase == "planned" {
		mode = "shadow"
	}
	exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode, planned_at) VALUES ($1, $2, $3, $3, now())`, account, ReleaseRepo, mode)
	wf := one(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Task', 1, now(), now()) RETURNING id::text`, account)
	exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, $2, '{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}', now())`, wf, account)
	titles := [3]string{"Show the week view on phones", "Sort invoices by due date", "Retry failed exports"}
	var runs [3]string
	for i, title := range titles {
		runs[i] = one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, repo_url, runtime, created_at, updated_at)
			VALUES ($1, $2, 1, 'builder', $3, 'in', 'running', 1, $4, $5, 'container', now(), now()) RETURNING id::text`, account, wf, title, "https://"+ReleaseRepo, ReleaseRepo)
	}
	train := func(phase, state, why string, ended bool) string {
		return one(`INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, base_sha, tip_sha, release_phase, release_lane, why, created_at, planned_at, ended_at)
			VALUES ($1, $2, $3, $4, 'builder', $5, $6, nullif($7, ''), 'shared', $8, now() - interval '40 minutes', now() - interval '40 minutes',
				CASE WHEN $9 THEN now() - interval '1 minute' END) RETURNING id::text`, account, ReleaseRepo, mode, state, base, tip, phase, why, ended)
	}
	step := func(id, kind string, ok bool, detail string) {
		exec(`INSERT INTO repo_merge_train_steps (train_id, account_id, kind, ok, detail, at) VALUES ($1, $2, $3, $4, $5, now() - interval '5 minutes')`, id, account, kind, ok, detail)
	}
	item := func(id string, place int, run string) {
		exec(`INSERT INTO repo_merge_train_items (train_id, account_id, run_id, place, sha, base_sha, tip_sha, commits) VALUES ($1, $2, $3, $4, $5, $6, $7, 2)`,
			id, account, run, place, strings.Repeat("c3", 20), base, tip)
	}
	request := func(run, id, status, detail string) {
		exec(`INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, requested_at, status, handover, train_id, detail, finished_at, landed_sha)
			VALUES ($1, $2, $3, 1, $4, now(), $5, '{}', nullif($6, '')::uuid, $7, CASE WHEN $5 <> 'landing' THEN now() END, CASE WHEN $5 IN ('landed', 'failed') THEN $8 ELSE '' END)`,
			account, run, ReleaseRepo, strings.Repeat("c3", 20), status, id, detail, tip)
	}
	if phase == "planned" {
		id := train("", "planned", "", false)
		step(id, "fetch", true, "main is at a1a1a1a")
		step(id, "assemble", true, "2 changes put together")
		for i, run := range runs[:2] {
			item(id, i+1, run)
			exec(`INSERT INTO repo_queue_items (run_id, account_id, repo, sha, signed_at, state, updated_at) VALUES ($1, $2, $3, $4, now(), 'train', now())`,
				run, account, ReleaseRepo, strings.Repeat("c3", 20))
		}
		return titles[0]
	}
	state, why, ended := "releasing", "", false
	switch phase {
	case "checking":
		why = "testing on release worker"
	case "ready":
		why = "waiting for second review"
	case "stopped":
		why = "failed deployment check: post:smoke"
	case "uncertain":
		why = "no proof that the exact tip landed, lease retained"
	case "blocked":
		state, why, ended = "failed", "second full check failed: suite", true
	case "closed":
		state, why, ended = "superseded", "watch passed", true
	}
	id := train(phase, state, why, ended)
	step(id, "preflight", true, "make preflight")
	step(id, "suite", phase != "blocked", "make test")
	item(id, 1, runs[0])
	item(id, 2, runs[1])
	status := map[string]string{"blocked": "canceled", "closed": "landed", "stopped": "failed"}[phase]
	if status == "" {
		status = "landing"
	}
	for _, run := range runs[:2] {
		request(run, id, status, why)
	}
	if phase == "stopped" || phase == "blocked" {
		exec(`UPDATE repo_queue_settings SET stopped = true, stopped_at = now(), stopped_by = 'land service', stopped_reason = $2 WHERE account_id = $1`, account, why)
		return titles[0]
	}
	request(runs[2], "", "landing", "This release is full. Waiting for the next release.")
	return titles[0]
}

// Commits of SeedStoppedLease: the branch as it is now, and the release.
var (
	StoppedBranchTip  = strings.Repeat("d4", 20)
	StoppedReleaseTip = strings.Repeat("b2", 20)
)

// SeedStoppedLease has the stopped release of SeedReleases hold a lease that it got for a push long over,
// ten minutes after it stopped, and gives the server's last reading of the branch and of two CI jobs, that
// old: contains and unit are pass, fail, waiting or unknown, or "" for none at all. It returns the lease.
func SeedStoppedLease(t *testing.T, d dbtest.DB, contains, unit string, age time.Duration) string {
	t.Helper()
	at := time.Now().UTC().Add(-age)
	read := map[string]any{"ci:unit": map[string]any{"Head": StoppedReleaseTip, "Result": "fail", "At": at.Add(-10 * time.Minute)}}
	say := func(name, head, result string) {
		if result == "" {
			return
		}
		if result == "unknown" {
			head = ""
		}
		read["now:"+name] = map[string]any{"Head": head, "Result": result, "At": at}
	}
	say("current", StoppedBranchTip, map[bool]string{true: "pass"}[contains != ""])
	say("contains", StoppedBranchTip, contains)
	say("ci:unit", StoppedReleaseTip, unit)
	say("ci:lint", StoppedReleaseTip, map[bool]string{true: "pass"}[unit != ""])
	lease := Value[string](t, d, `INSERT INTO repo_land_leases (account_id, repo, train_id, release_lane, acquired_at, expires_at)
		SELECT account_id, repo, id, 'shared', now() - interval '30 minutes', now() - interval '20 minutes' FROM repo_merge_trains WHERE release_phase = 'stopped' RETURNING id::text`)
	Exec(t, d, `UPDATE repo_merge_trains SET release_lease = $1, release_until = now() - interval '20 minutes', release_samples = $2, why = 'failed deployment check: ci:unit' WHERE release_phase = 'stopped'`, lease, read)
	Exec(t, d, `UPDATE repo_land_requests SET finished_at = now() - interval '10 minutes', detail = 'failed deployment check: ci:unit', lease_id = $1 WHERE train_id IS NOT NULL`, lease)
	Exec(t, d, `UPDATE repo_queue_settings SET stopped_at = now() - interval '10 minutes', stopped_reason = 'failed deployment check: ci:unit'`)
	return lease
}

// SeedCleared is SeedStoppedLease's release after the owner cleared it, with the branch having it or not.
func SeedCleared(t *testing.T, d dbtest.DB, landed bool) {
	t.Helper()
	state, phase, says := "failed", "blocked", "did not have the release. CI on its commit was still red: unit."
	if landed {
		state, phase, says = "superseded", "closed", "had the release. CI on its commit was green."
	}
	Exec(t, d, `UPDATE repo_land_leases SET released_at = now()`)
	Exec(t, d, `INSERT INTO repo_merge_train_steps (train_id, account_id, kind, ok, detail, at)
		SELECT id, account_id, 'stopped', false, why, now() - interval '10 minutes' FROM repo_merge_trains WHERE release_phase = 'stopped'`)
	Exec(t, d, `INSERT INTO repo_merge_train_steps (train_id, account_id, kind, ok, detail, at)
		SELECT id, account_id, 'cleared', true, $1, now() FROM repo_merge_trains WHERE release_phase = 'stopped'`,
		"By account:owner. The branch at d4d4d4d4d4d4 "+says+" Reason: the job passed when it ran again")
	Exec(t, d, `UPDATE repo_merge_trains SET state = $1, release_phase = $2, ended_at = now() WHERE release_phase = 'stopped'`, state, phase)
}

// SeedHeldLand gives account's merge queue (SeedReleases, or its own with nothing in it) a single run whose
// landing is over with an unknown result and has the branch, all of it invented. It returns the lease.
func SeedHeldLand(t *testing.T, d dbtest.DB, account int64) string {
	t.Helper()
	Exec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('builder', now()) ON CONFLICT DO NOTHING")
	Exec(t, d, "INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('builder', $1, 'held', now()) ON CONFLICT DO NOTHING", account)
	var lease string
	if err := d.Owner.QueryRow(t.Context(), `WITH s AS (INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'land', 'land') ON CONFLICT DO NOTHING),
		w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Repair', 1, now(), now()) RETURNING id),
		v AS (INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, $1, '{"steps":[{"id":"land","kind":"step"}]}', now() FROM w RETURNING workflow_id),
		r AS (INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, repo_url, runtime, created_at, updated_at)
			SELECT $1, workflow_id, 1, 'builder', 'Round totals on invoices', 'in', 'running', 0, 'https://' || $2, $2, 'container', now(), now() FROM v RETURNING id),
		c AS (INSERT INTO commands (host, kind, args, status, attempts, created_at, sent_at, finished_at, expires_at)
			VALUES ('builder', 'run_container_land', '{}', 'succeeded', 2, now() - interval '20 minutes', now() - interval '20 minutes', now() - interval '19 minutes', now() + interval '4 hours') RETURNING id),
		l AS (INSERT INTO repo_land_leases (account_id, repo, run_id, release_lane, acquired_at, expires_at)
			SELECT $1, $2, id, 'shared', now() - interval '20 minutes', now() + interval '4 hours' FROM r RETURNING id, run_id),
		q AS (INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, status, lease_id, command_id, requested_at, started_at, finished_at, detail)
			SELECT $1, l.run_id, $2, 0, $3, 'uncertain', l.id, c.id, now() - interval '21 minutes', now() - interval '20 minutes', now() - interval '19 minutes',
				'git reported no outcome for the branch' FROM l, c)
		SELECT id::text FROM l`, account, ReleaseRepo, strings.Repeat("c3", 20)).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	return lease
}
