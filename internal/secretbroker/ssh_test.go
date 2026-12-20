package secretbroker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/sshaccess"
)

// sshFixture is the broker fixture with the account's user CA sealed in the broker, a target and
// a run credential with a gateway token that allows the ssh route.
type sshFixture struct {
	fixture
	ca       ssh.Signer
	hostKey  string
	targetID string
	runTok   string
	gw       string // igt_ with the ssh route, from host-a
}

func setupSSH(t *testing.T) sshFixture {
	t.Helper()
	f := sshFixture{fixture: setup(t)}
	_, caPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if f.ca, err = ssh.NewSignerFromKey(caPriv); err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(caPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.b.PutRoot(ctx, 1, SSHCARoot, pem.EncodeToMemory(block)); err != nil {
		t.Fatal(err)
	}
	hostPub, _, _ := ed25519.GenerateKey(rand.Reader)
	hk, _ := ssh.NewPublicKey(hostPub)
	f.hostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hk)))
	f.targetID, err = f.admin.CreateSSHTarget(ctx, 1, "zach", SSHTarget{Name: "web-1", Address: "web-1.example.com", Port: 2222,
		Login: "ops", Principal: "intelligence-target-web-1", HostKeys: []string{f.hostKey + " web-1"}, MaxSessionSeconds: 1800})
	if err != nil {
		t.Fatal(err)
	}
	f.runTok, _ = f.mint(t, 1, f.run, "c1")
	gw, _, err := f.creds.MintGateway(ctx, f.runTok, runcreds.Binding{Host: "host-a", ContainerID: "c1"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"ssh"}})
	if err != nil {
		t.Fatal(err)
	}
	f.gw = gw.Reveal()
	return f
}

func (f sshFixture) grantSSH(t *testing.T, g SSHGrantSpec) string {
	t.Helper()
	if g.RunID == "" {
		g.RunID = f.run
	}
	if g.Target == "" {
		g.Target = "web-1"
	}
	if g.ExpiresAt.IsZero() {
		g.ExpiresAt = f.clk.now().Add(time.Hour)
	}
	id, err := f.admin.GrantSSH(ctx, 1, "zach", g)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSSHCertificateForAGrantedRun(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	grant := f.grantSSH(t, SSHGrantSpec{Reason: "rotate the web logs", ExpiresAt: f.clk.now().Add(10 * time.Minute)})
	s, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "journalctl -u web -n 50"})
	if err != nil {
		t.Fatal(err)
	}
	if s.GrantID != grant || s.TargetID != f.targetID || s.Addr != "web-1.example.com:2222" || s.Login != "ops" ||
		len(s.HostKeys) != 1 || s.HostKeys[0] != f.hostKey {
		t.Fatalf("session %+v", s)
	}
	c := s.Key.Cert
	if got := strings.Join(c.ValidPrincipals, ","); got != "intelligence-target-web-1,"+sshaccess.RunPrincipal(f.run) {
		t.Fatalf("principals %q", got)
	}
	// Until the grant's end (10 minutes), sooner than the target's longest session (30).
	if want := f.clk.now().Add(10 * time.Minute).Unix(); int64(c.ValidBefore) != want || !s.ExpiresAt.Equal(time.Unix(want, 0)) {
		t.Fatalf("valid before %d, expires %v, want %d", c.ValidBefore, s.ExpiresAt, want)
	}
	if c.CriticalOptions["force-command"] != s.Command || !strings.Contains(s.Command, "journalctl -u web -n 50") {
		t.Fatalf("force-command %q, command %q", c.CriticalOptions["force-command"], s.Command)
	}
	if !bytesEqual(c.SignatureKey.Marshal(), f.ca.PublicKey().Marshal()) {
		t.Fatal("not signed by the account's CA")
	}
	if _, err := s.Key.Signer(); err != nil {
		t.Fatal(err)
	}
	var kind, ref, delivery string
	if err := f.d.Owner.QueryRow(ctx, `SELECT kind, upstream_ref, delivery FROM derived_credentials WHERE id = $1::uuid`, s.CredentialID).
		Scan(&kind, &ref, &delivery); err != nil || kind != "ssh_cert" || ref != grant || delivery != "proxy" {
		t.Fatalf("derived credential %s %s %s %v", kind, ref, delivery, err)
	}
	if f.events(t, "mint") == 0 {
		t.Fatal("no mint event")
	}
	// The target's longest session bounds a longer grant.
	f2 := setupSSH(t)
	f2.grantSSH(t, SSHGrantSpec{ExpiresAt: f2.clk.now().Add(5 * time.Hour)})
	s2, err := f2.b.SSHSession(ctx, SSHRequest{GatewayToken: f2.gw, Host: "host-a", Target: "web-1", Command: "uptime"})
	if err != nil {
		t.Fatal(err)
	}
	if want := f2.clk.now().Add(30 * time.Minute).Unix(); int64(s2.Key.Cert.ValidBefore) != want {
		t.Fatalf("valid before %d, want the target's 30 minutes %d", s2.Key.Cert.ValidBefore, want)
	}
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

func TestSSHCertificateRefusals(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	var denied *DeniedError
	req := SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "uptime"}
	// No grant yet.
	if _, err := f.b.SSHSession(ctx, req); !errors.As(err, &denied) {
		t.Fatalf("no grant: %v", err)
	}
	if f.events(t, "deny") == 0 {
		t.Fatal("no deny event")
	}
	f.grantSSH(t, SSHGrantSpec{})
	// From another host, or with a token that does not allow the route.
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-b", Target: "web-1", Command: "uptime"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("other host: %v", err)
	}
	noRoute, _, err := f.creds.MintGateway(ctx, f.runTok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: noRoute.Reveal(), Host: "host-a", Target: "web-1", Command: "uptime"}); !errors.As(err, &denied) {
		t.Fatalf("no ssh route: %v", err)
	}
	// A target that does not exist, and a bad request.
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "db-1", Command: "uptime"}); !errors.As(err, &denied) {
		t.Fatalf("unknown target: %v", err)
	}
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1"}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("no command: %v", err)
	}
	// Another run of the same account has no grant.
	otherTok, _ := f.mint(t, 1, f.otherRun, "c2")
	otherGW, _, err := f.creds.MintGateway(ctx, otherTok, runcreds.Binding{Host: "host-a", ContainerID: "c2"}, runcreds.GatewaySpec{Routes: []string{"ssh"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: otherGW.Reveal(), Host: "host-a", Target: "web-1", Command: "uptime"}); !errors.As(err, &denied) {
		t.Fatalf("another run: %v", err)
	}
	// It works, then the grant expires.
	if _, err := f.b.SSHSession(ctx, req); err != nil {
		t.Fatal(err)
	}
	f.clk.add(61 * time.Minute)
	if _, err := f.b.SSHSession(ctx, req); !errors.As(err, &denied) && !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired grant: %v", err)
	}
}

func TestSSHCertificateWithoutTheCA(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	f.grantSSH(t, SSHGrantSpec{})
	if _, err := f.d.Owner.Exec(ctx, `DELETE FROM secret_broker_roots WHERE name = $1`, SSHCARoot); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "uptime"}); !errors.Is(err, ErrEngine) {
		t.Fatalf("err = %v, want ErrEngine", err)
	}
}

func TestSSHGrantPinnedToACommand(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	f.grantSSH(t, SSHGrantSpec{Command: "systemctl restart web"})
	var denied *DeniedError
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "rm -rf /"}); !errors.As(err, &denied) {
		t.Fatalf("another command: %v", err)
	}
	s, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "systemctl restart web"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Command, "systemctl restart web") {
		t.Fatalf("command %q", s.Command)
	}
}

func TestSSHGrantsEndWithRevocationRunEndAndTargetRemoval(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	req := SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "uptime"}
	var denied *DeniedError
	g := f.grantSSH(t, SSHGrantSpec{})
	if err := f.admin.RevokeSSHGrant(ctx, 1, "zach", g); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.RevokeSSHGrant(ctx, 1, "zach", g); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if _, err := f.b.SSHSession(ctx, req); !errors.As(err, &denied) {
		t.Fatalf("revoked: %v", err)
	}
	// The target's removal revokes its grants.
	g2 := f.grantSSH(t, SSHGrantSpec{})
	if err := f.admin.DisableSSHTarget(ctx, 1, f.targetID); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_reason FROM ssh_grants WHERE id = $1::uuid`, g2).Scan(&reason); err != nil || reason != "target_disabled" {
		t.Fatalf("reason %q %v", reason, err)
	}
	if _, err := f.admin.GrantSSH(ctx, 1, "zach", SSHGrantSpec{RunID: f.run, Target: "web-1", ExpiresAt: f.clk.now().Add(time.Hour)}); err == nil {
		t.Fatal("granted a removed target")
	}
	// The run's end revokes its grants.
	if _, err := f.admin.CreateSSHTarget(ctx, 1, "zach", SSHTarget{Name: "web-1", Address: "192.0.2.7", Login: "ops", Principal: "ops",
		HostKeys: []string{f.hostKey}}); err != nil {
		t.Fatal(err)
	}
	g3 := f.grantSSH(t, SSHGrantSpec{})
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled' WHERE id = $1::uuid`, f.run); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_reason FROM ssh_grants WHERE id = $1::uuid`, g3).Scan(&reason); err != nil || reason != "run_ended" {
		t.Fatalf("reason %q %v", reason, err)
	}
	if _, err := f.admin.GrantSSH(ctx, 1, "zach", SSHGrantSpec{RunID: f.run, Target: "web-1", ExpiresAt: f.clk.now().Add(time.Hour)}); err == nil {
		t.Fatal("granted an ended run")
	}
}

func TestSSHAdminValidates(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	var in *InputError
	for _, bad := range []SSHTarget{
		{Name: "Web", Address: "a.example.com", Login: "ops", Principal: "ops", HostKeys: []string{f.hostKey}},
		{Name: "w", Address: "a b", Login: "ops", Principal: "ops", HostKeys: []string{f.hostKey}},
		{Name: "w", Address: "a.example.com", Login: "Ops;", Principal: "ops", HostKeys: []string{f.hostKey}},
		{Name: "w", Address: "a.example.com", Login: "ops", Principal: "ops"},
		{Name: "w", Address: "a.example.com", Login: "ops", Principal: "ops", HostKeys: []string{"not a key"}},
		{Name: "w", Address: "a.example.com", Login: "ops", Principal: "ops", HostKeys: []string{f.hostKey}, MaxSessionSeconds: 9 * 3600},
		{Name: "w", Address: "a.example.com", Port: 70000, Login: "ops", Principal: "ops", HostKeys: []string{f.hostKey}},
	} {
		if _, err := f.admin.CreateSSHTarget(ctx, 1, "zach", bad); !errors.As(err, &in) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	if _, err := f.admin.CreateSSHTarget(ctx, 1, "zach", SSHTarget{Name: "web-1", Address: "a.example.com", Login: "ops", Principal: "ops",
		HostKeys: []string{f.hostKey}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	for _, bad := range []SSHGrantSpec{
		{RunID: f.run, Target: "web-1", ExpiresAt: f.clk.now().Add(-time.Minute)},
		{RunID: f.run, Target: "web-1", ExpiresAt: f.clk.now().Add(25 * time.Hour)},
		{RunID: f.run, Target: "web-1", ExpiresAt: f.clk.now().Add(time.Hour), Command: strings.Repeat("x", 5000)},
	} {
		if _, err := f.admin.GrantSSH(ctx, 1, "zach", bad); !errors.As(err, &in) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	// Another account's run or target is not found.
	if _, err := f.admin.GrantSSH(ctx, 2, "zach", SSHGrantSpec{RunID: f.run, Target: "web-1", ExpiresAt: f.clk.now().Add(time.Hour)}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other account: %v", err)
	}
	if _, err := f.admin.GrantSSH(ctx, 1, "zach", SSHGrantSpec{RunID: f.run, Target: "nope", ExpiresAt: f.clk.now().Add(time.Hour)}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown target: %v", err)
	}
	// A V1 run gets no grant: its agents use the host's own SSH.
	var v1 string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'paseo', '/srv/src/acme') RETURNING id::text`, f.wf).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.GrantSSH(ctx, 1, "zach", SSHGrantSpec{RunID: v1, Target: "web-1", ExpiresAt: f.clk.now().Add(time.Hour)}); !errors.As(err, &in) {
		t.Fatalf("V1 run: %v", err)
	}
}

// The sweep settles each session certificate once it ends or its grant is revoked.
func TestSweepSettlesSSHCertificates(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	g := f.grantSSH(t, SSHGrantSpec{})
	s, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "uptime"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var result string
	read := func() {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1::uuid`, s.CredentialID).Scan(&result); err != nil {
			t.Fatal(err)
		}
	}
	if read(); result != "" {
		t.Fatalf("settled a live certificate: %q", result)
	}
	if err := f.admin.RevokeSSHGrant(ctx, 1, "zach", g); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if read(); result != "ok" {
		t.Fatalf("revoke_result %q, want ok", result)
	}
	if f.events(t, "revoke") == 0 {
		t.Fatal("no revoke event")
	}
}

func TestSSHSessionOverTheSocket(t *testing.T) {
	t.Parallel()
	f := setupSSH(t)
	path := filepath.Join(t.TempDir(), "b.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(srvCtx, f.b, ln, "test") }()
	t.Cleanup(func() { stop(); <-done })
	c := NewClient(path)
	var denied *DeniedError
	if _, err := c.SSH(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "uptime"}); !errors.As(err, &denied) {
		t.Fatalf("no grant: %v", err)
	}
	grant := f.grantSSH(t, SSHGrantSpec{})
	s, err := c.SSH(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-a", Target: "web-1", Command: "uptime"})
	if err != nil {
		t.Fatal(err)
	}
	if s.GrantID != grant || s.Addr != "web-1.example.com:2222" || s.Login != "ops" || s.RunID != f.run || s.AccountID != 1 ||
		len(s.HostKeys) != 1 || !strings.Contains(s.Command, "uptime") || s.CredentialID == "" || s.ExpiresAt.IsZero() {
		t.Fatalf("session %+v", s)
	}
	if _, err := s.Key.Signer(); err != nil {
		t.Fatalf("the key and certificate did not survive the socket: %v", err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v", s, s), "PRIVATE KEY") {
		t.Fatal("printing the session prints its key")
	}
	if _, err := c.SSH(ctx, SSHRequest{GatewayToken: f.gw, Host: "host-b", Target: "web-1", Command: "uptime"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("other host: %v", err)
	}
}
