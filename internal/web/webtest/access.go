package webtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
	"golang.org/x/crypto/ssh"
)

// RunAccess is throwaway access state for the run page's Access panel: a live V2 run, an
// ended V2 run and a V1 run of one workflow, the account's PDW and a declared proxy secret, the
// approvals the broker asked for (one waiting of each, and one each approved, denied, used and
// left pending when its run ended), an SSH target with a removed one beside it, and grants and
// sessions in every state.
type RunAccess struct {
	Live, Ended, V1                                 string
	PDWApproval, ProxyApproval                      string
	Approved, Denied, Used, EndedApproval           string
	Target, RemovedTarget                           string
	LiveGrant, ExpiredGrant, RevokedGrant, RunGrant string
}

// SeedRunAccess seeds h's account with a RunAccess. Every value is invented.
func SeedRunAccess(t *testing.T, h http.Handler, d dbtest.DB) RunAccess {
	t.Helper()
	ctx := t.Context()
	acct := serverOf(t, h).Account
	SendReport(t, h, WorkflowReport())
	wf := CreateWorkflow(t, h, workflow.Starting)
	var f RunAccess
	f.Live = StartRun(t, h, wf, "Rotate the example web certificates")
	f.Ended = StartRun(t, h, wf, "Earlier certificate check")
	f.V1 = StartRun(t, h, wf, "A V1 run")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	scan := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`UPDATE workflow_runs SET runtime = 'container', status = 'running', title = 'Rotate certificates' WHERE id = $1`, f.Live)
	exec(`UPDATE workflow_runs SET runtime = 'container', status = 'running', title = 'Check certificates' WHERE id = $1`, f.Ended)
	exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, f.V1)

	var pdw, proxy string
	scan(&pdw, `INSERT INTO secret_catalog (account_id, name, engine, delivery_default, sensitivity, approval, created_by)
		VALUES ($1, 'pdw', 'pdw', 'proxy', 'high', 'per_run', 'someone') RETURNING id::text`, acct.ID)
	scan(&proxy, `INSERT INTO secret_catalog (account_id, name, vault_item_id, delivery_default, proxy_rule, sensitivity, approval, created_by)
		VALUES ($1, 'example/STATUS_API_KEY', 'item-1', 'proxy', '{"host":"api.example.com","header":"Authorization","template":"Bearer {{value}}"}', 'spend', 'per_use', 'someone') RETURNING id::text`, acct.ID)
	// Live grants: PDW account-wide with no access pinned (write, unless the run asks for read);
	// the proxy secret account-wide as requested, and for this workflow pinned to exec_env, a
	// delivery into the container.
	exec(`INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, granted_by) VALUES ($1, $2, 'account_default', '', 'someone')`, acct.ID, pdw)
	exec(`INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, granted_by) VALUES ($1, $2, 'account_default', '', 'someone')`, acct.ID, proxy)
	exec(`INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, delivery, granted_by) VALUES ($1, $2, 'workflow', $3, 'exec_env', 'someone')`, acct.ID, proxy, wf)
	for _, run := range []string{f.Live, f.Ended} {
		exec(`INSERT INTO secret_requests (account_id, run_id, name, delivery, source, why, access) VALUES ($1, $2, 'pdw', 'proxy', 'workflow', 'The workflow declares pdw: read.', 'read')`, acct.ID, run)
		exec(`INSERT INTO secret_requests (account_id, run_id, name, delivery, source, why) VALUES ($1, $2, 'example/STATUS_API_KEY', 'proxy', 'workflow', 'The workflow declares it.')`, acct.ID, run)
	}
	approval := func(dst *string, catalog, run, scope, why string) {
		t.Helper()
		scan(dst, `INSERT INTO secret_approvals (account_id, catalog_id, run_id, scope, why, cost_estimate, requested_at)
			VALUES ($1, $2, $3, $4, $5, CASE WHEN $4 = 'per_use' THEN 'under $0.01' ELSE '' END, now() - interval '3 minutes') RETURNING id::text`, acct.ID, catalog, run, scope, why)
	}
	approval(&f.PDWApproval, pdw, f.Live, "per_run", "PDW for this run")
	approval(&f.ProxyApproval, proxy, f.Live, "per_use", "check the status page")
	approval(&f.Approved, proxy, f.Ended, "per_run", "")
	exec(`UPDATE secret_approvals SET scope = 'per_use', status = 'approved', decided_at = now() - interval '50 minutes', decided_by = 'someone', used_at = now() - interval '49 minutes' WHERE id = $1`, f.Approved)
	f.Used = f.Approved
	approval(&f.Approved, pdw, f.Ended, "per_run", "")
	exec(`UPDATE secret_approvals SET status = 'approved', decided_at = now() - interval '55 minutes', decided_by = 'someone' WHERE id = $1`, f.Approved)
	approval(&f.Denied, proxy, f.Ended, "per_use", "list invoices")
	exec(`UPDATE secret_approvals SET status = 'denied', decided_at = now() - interval '45 minutes', decided_by = 'someone' WHERE id = $1`, f.Denied)
	approval(&f.EndedApproval, proxy, f.Ended, "per_use", "one more call")

	key, _ := SynthHostKey(t)
	scan(&f.Target, `INSERT INTO ssh_targets (account_id, name, address, port, login, principal, host_keys, max_session, created_by)
		VALUES ($1, 'web-1', 'web-1.example.com', 22, 'ops', 'intelligence-web-1', ARRAY[$2], interval '1 hour', 'someone') RETURNING id::text`, acct.ID, key)
	scan(&f.RemovedTarget, `INSERT INTO ssh_targets (account_id, name, address, port, login, principal, host_keys, max_session, created_by, disabled_at)
		VALUES ($1, 'old-db', 'old-db.example.com', 2222, 'ops', 'intelligence-old-db', ARRAY[$2], interval '1 hour', 'someone', now() - interval '1 day') RETURNING id::text`, acct.ID, key)
	grant := func(dst *string, run, command string, ago, lasts time.Duration) {
		t.Helper()
		scan(dst, `INSERT INTO ssh_grants (account_id, run_id, target_id, command, reason, granted_by, granted_at, expires_at)
			VALUES ($1, $2, $3, nullif($4, ''), 'certificate rotation', 'someone', now() - make_interval(secs => $5), now() - make_interval(secs => $5) + make_interval(secs => $6)) RETURNING id::text`,
			acct.ID, run, f.Target, command, ago.Seconds(), lasts.Seconds())
	}
	grant(&f.LiveGrant, f.Live, "systemctl status web", 5*time.Minute, 30*time.Minute)
	grant(&f.ExpiredGrant, f.Live, "", 2*time.Hour, 15*time.Minute)
	grant(&f.RevokedGrant, f.Live, "systemctl reload web", 20*time.Minute, time.Hour)
	exec(`UPDATE ssh_grants SET revoked_at = now() - interval '10 minutes', revoked_by = 'someone', revoke_reason = 'manual' WHERE id = $1`, f.RevokedGrant)
	grant(&f.RunGrant, f.Ended, "uptime", 40*time.Minute, time.Hour)
	exec(`INSERT INTO ssh_sessions (account_id, grant_id, run_id, target_id, host, command_match, command_bytes, cert_serial, started_at, expires_at, ended_at, end_reason, exit_status)
		VALUES ($1, $2, $3, $4, 'host-1', 'pinned', 20, '7', now() - interval '4 minutes', now() + interval '20 minutes', now() - interval '4 minutes' + interval '2 seconds', 'exit', 0)`,
		acct.ID, f.LiveGrant, f.Live, f.Target)
	exec(`INSERT INTO ssh_sessions (account_id, grant_id, run_id, target_id, host, command_match, command_bytes, cert_serial, started_at, expires_at)
		VALUES ($1, $2, $3, $4, 'host-1', 'pinned', 20, '8', now() - interval '1 minute', now() + interval '20 minutes')`,
		acct.ID, f.LiveGrant, f.Live, f.Target)

	// The earlier run ends: its pending approval is left as asked (run_ended), its grant revoked.
	exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() - interval '30 minutes' WHERE id = $1`, f.Ended)
	return f
}

// SynthHostKey is a fresh synthetic OpenSSH public host key line and its SHA256 fingerprint.
func SynthHostKey(t *testing.T) (line, fingerprint string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))), ssh.FingerprintSHA256(pk)
}

// SynthPrivateKey is a fresh synthetic OpenSSH private key, PEM.
func SynthPrivateKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

// SSHTarget is the synthetic target name with hostKey pinned (with a comment), as a page sends it.
func SSHTarget(name, hostKey string) secretbroker.SSHTarget {
	return secretbroker.SSHTarget{Name: name, Address: name + ".example.com", Port: 2222, Login: "ops",
		Principal: "intelligence-target-" + name, HostKeys: []string{hostKey + " root@" + name}, MaxSessionSeconds: 1800}
}

// SSHReviewDigest is the digest of target's review, as POST /api/ssh-targets/review answers it.
func SSHReviewDigest(t *testing.T, target secretbroker.SSHTarget) string {
	t.Helper()
	r, err := secretbroker.ReviewSSHTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	return r.Digest()
}

// SSHTargetBody is a confirmed registration request for a synthetic target, as reviewed.
func SSHTargetBody(t *testing.T, name, hostKey string, fingerprint string) string {
	t.Helper()
	target := SSHTarget(name, hostKey)
	return SSHTargetBodyOf(t, target, true, SSHReviewDigest(t, target), fingerprint)
}

// SSHTargetBodyOf is a registration request for target: the owner's confirmation, the reviewed
// digest and fingerprints.
func SSHTargetBodyOf(t *testing.T, target secretbroker.SSHTarget, verified bool, digest string, fingerprints ...string) string {
	t.Helper()
	return JSON(t, map[string]any{
		"name": target.Name, "address": target.Address, "port": target.Port, "login": target.Login, "principal": target.Principal,
		"host_keys": target.HostKeys, "max_session_seconds": target.MaxSessionSeconds,
		"host_keys_verified": verified, "review_digest": digest, "fingerprints": fingerprints,
	})
}

// SSHTestRun is a live V2 container run of the fixture's account.
func SSHTestRun(t *testing.T, d dbtest.DB, account int64) string {
	t.Helper()
	var wf, run string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'ops', 1, now(), now()) RETURNING id::text`, account).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, account); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, account, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// FakeSecretRequests is the secret broker's Evaluate, recording what each run asked for.
type FakeSecretRequests struct {
	mu   sync.Mutex
	reqs map[string][]secretbroker.Requested // by run
	acct []int64
}

func (f *FakeSecretRequests) Evaluate(_ context.Context, account int64, o secretbroker.Owner, reqs []secretbroker.Requested) ([]secretbroker.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reqs == nil {
		f.reqs = map[string][]secretbroker.Requested{}
	}
	f.reqs[o.RunID] = append(f.reqs[o.RunID], reqs...)
	f.acct = append(f.acct, account)
	var out []secretbroker.Decision
	for _, r := range reqs {
		out = append(out, secretbroker.Decision{Name: r.Name, Status: "ungranted"})
	}
	return out, nil
}

func (f *FakeSecretRequests) Of(run string) []secretbroker.Requested {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[run]
}

func AddAudit(t *testing.T, d dbtest.DB, account int64, minutesAgo int, actorKind, actorID, action, objectType, objectID, result, summary, deleted, device string) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO audit
		(account_id, at, actor_kind, actor_id, action, object_kind, object_id, result, data, client)
		VALUES ($1, now() - $2 * interval '1 minute', $3, $4, $5, $6, $7, $8, $9::text::jsonb || jsonb_build_object('deleted_counts', $10::text::jsonb), jsonb_build_object('device', $11::text))`,
		account, minutesAgo, actorKind, actorID, action, objectType, objectID, result, summary, deleted, device); err != nil {
		t.Fatal(err)
	}
}

// JSON is v's JSON.
func JSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
