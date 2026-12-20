package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/sshaccess"
	"github.com/zachlatta/intelligence/internal/sshaccess/sshlab"
)

// TestSSHAccessEndToEnd is a V2 run's SSH access as it runs: the owner's target and grant (the
// server's Admin), the run credential and its gateway token with the ssh route (runcreds), the
// secret broker as its own database role over its Unix socket (holding the user CA sealed), the
// gateway's /ssh/ route with the real token verifier, revocation listener and session records,
// the run container's relay, which adds the token, and an isolated OpenSSH target (sshlab). The
// agent's side holds no key and no token. It checks a session runs, the owner's revocation and the
// run's end each end a session in flight and its command on the target, a revoked grant refuses
// the next session, and the broker settles every certificate.
func TestSSHAccessEndToEnd(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	f := newDBFixture(t)
	ctx := context.Background()
	var run string
	for _, q := range []string{
		`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000e2', 1, 'ops', 1, now(), now())`,
		`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-0000000000e2', 1, 1, '{"steps":[]}'::jsonb, now())`,
	} {
		if _, err := f.d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, '00000000-0000-4000-8000-0000000000e2', 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '') RETURNING id::text`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	// The run's credential and its gateway token, as the host agent gets them.
	store := &runcreds.Store{DB: f.d.Owner}
	root, _, err := store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	gwTok, _, err := store.MintGateway(ctx, root.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c1"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"ssh"}})
	if err != nil {
		t.Fatal(err)
	}

	// The broker, as its own role, with the account's user CA sealed; served on its socket.
	broker := &secretbroker.Broker{DB: dbtest.SecretBroker(t, f.d), Box: newBox(t)}
	if err := broker.PutRoot(ctx, 1, secretbroker.SSHCARoot, l.CAKeyPEM); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "broker.sock")
	ln, err := secretbroker.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	runUntilCleanup(t, func(c context.Context) { _ = secretbroker.Serve(c, broker, ln, "test") })

	// The owner's target and grant.
	admin := &secretbroker.Admin{DB: f.d.Owner}
	host, port, _ := strings.Cut(l.Addr, ":")
	portN, _ := strconv.Atoi(port)
	targetID, err := admin.CreateSSHTarget(ctx, 1, "ann", secretbroker.SSHTarget{Name: "lab", Address: host, Port: portN, Login: l.Login,
		Principal: "intelligence-target-lab", HostKeys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(l.HostKey)))}, MaxSessionSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := admin.GrantSSH(ctx, 1, "ann", secretbroker.SSHGrantSpec{RunID: run, Target: "lab", Reason: "check disk", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	// The gateway's route, as Run wires it.
	pool := f.pool(t)
	verifier := &gatewayauth.Verifier{DB: pool}
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	grants := &DBSSHGrants{DB: pool}
	route := &SSHRoute{Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"}, Source: secretbroker.NewClient(sock), Grants: grants,
		Log: &DBSSHSessions{DB: pool}, Recheck: time.Hour, Logf: t.Logf}
	runUntilCleanup(t, func(c context.Context) { grants.Run(c, func(g string) { route.Revoke(g) }, t.Logf) })
	verifier.OnCut = func(id string) { route.Cut(id) }
	gw := httptest.NewServer(route)
	defer gw.Close()
	gwURL, _ := url.Parse(gw.URL)
	// The run container's relay: the agent's side sends no token.
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gwURL, Token: func(context.Context) (string, error) { return gwTok.Reveal(), nil }})
	defer relay.Close()
	sshURL := relay.URL + "/ssh/lab"

	// 1. A session runs and is recorded.
	var out bytes.Buffer
	end, err := sshaccess.Exec(ctx, sshURL, "echo disk ok; exit 3", nil, &out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if end.Ended != sshaccess.EndExit || end.ExitStatus != 3 || out.String() != "disk ok\n" {
		t.Fatalf("end %+v stdout %q", end, out.String())
	}
	sessionEnd := func(command string) (reason string) {
		t.Helper()
		_ = f.d.Owner.QueryRow(ctx, `SELECT end_reason FROM ssh_sessions WHERE command = $1 ORDER BY started_at DESC LIMIT 1`, command).Scan(&reason)
		return reason
	}
	eventually(t, "the first session's record", func() bool { return sessionEnd("echo disk ok; exit 3") == "exit" })

	long := func(name string) (int, chan sshaccess.End, string) {
		t.Helper()
		pidFile := filepath.Join(l.StateDir, name+".pid")
		cmd := fmt.Sprintf(`echo $$ > %s; sleep 300 & wait`, pidFile)
		ends := make(chan sshaccess.End, 1)
		go func() {
			end, err := sshaccess.Exec(ctx, sshURL, cmd, nil, nil, nil)
			if err != nil {
				end.Message = err.Error()
			}
			ends <- end
		}()
		return sshlab.ReadPid(t, pidFile, 10*time.Second), ends, cmd
	}
	wait := func(ends chan sshaccess.End, want string) {
		t.Helper()
		select {
		case e := <-ends:
			if e.Ended != want {
				t.Fatalf("end %+v, want %s", e, want)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("the session did not end (%s)", want)
		}
	}

	// 2. The owner revokes the grant while a command runs: NOTIFY ends it on the target at once.
	pid, ends, cmd := long("revoked")
	start := time.Now()
	if err := admin.RevokeSSHGrant(ctx, 1, "ann", grant); err != nil {
		t.Fatal(err)
	}
	wait(ends, sshaccess.EndRevoked)
	sshlab.WaitDead(t, pid, 10*time.Second)
	t.Logf("revocation to the command's end on the target: %v", time.Since(start).Round(time.Millisecond))
	eventually(t, "the revoked session's record", func() bool { return sessionEnd(cmd) == "revoked" })

	// 3. The revoked grant refuses the next session, before any connection to the target.
	var refusal *sshaccess.Error
	if _, err := sshaccess.Exec(ctx, sshURL, "uptime", nil, nil, nil); !errors.As(err, &refusal) || refusal.Status != 403 {
		t.Fatalf("after the revocation: %v", err)
	}

	// 4. A new grant; the run ends while a command runs.
	if _, err := admin.GrantSSH(ctx, 1, "ann", secretbroker.SSHGrantSpec{RunID: run, Target: "lab", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	pid, ends, cmd = long("run-ended")
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'succeeded' WHERE id = $1::uuid`, run); err != nil {
		t.Fatal(err)
	}
	wait(ends, sshaccess.EndRevoked)
	sshlab.WaitDead(t, pid, 10*time.Second)
	eventually(t, "the run-ended session's record", func() bool { return sessionEnd(cmd) == "revoked" })

	// 5. Cleanup: no session open, every grant revoked, every certificate settled by the sweep.
	if _, err := broker.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var open, live, unsettled, certs int
	if err := f.d.Owner.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM ssh_sessions WHERE ended_at IS NULL),
			(SELECT count(*) FROM ssh_grants WHERE revoked_at IS NULL),
			(SELECT count(*) FROM derived_credentials WHERE kind = 'ssh_cert' AND revoke_result = ''),
			(SELECT count(*) FROM derived_credentials WHERE kind = 'ssh_cert')`).Scan(&open, &live, &unsettled, &certs); err != nil {
		t.Fatal(err)
	}
	if open != 0 || live != 0 || unsettled != 0 || certs != 3 {
		t.Fatalf("open sessions %d, live grants %d, unsettled certificates %d of %d", open, live, unsettled, certs)
	}
	var state string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state FROM ssh_grant_status WHERE id = $1::uuid AND target_id = $2::uuid`, grant, targetID).Scan(&state); err != nil || state != "revoked" {
		t.Fatalf("grant state %q %v", state, err)
	}
	// No key or token in any row.
	var dump string
	if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(row_to_json(s)::text, ' '), '') FROM ssh_sessions s`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dump, gwTok.Reveal()) || strings.Contains(dump, "PRIVATE KEY") {
		t.Fatal("a token or key reached ssh_sessions")
	}
}
