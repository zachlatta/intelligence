package secretbroker

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// shell opens a shell session of account 1 on host-a in repo, and returns its id, run token and a
// gateway token with every route a shell's may have.
func (f fixture) shell(t *testing.T, repo string) (id, tok, gw string) {
	t.Helper()
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO shell_sessions (account_id, host, repo_url, image, created_at)
		VALUES (1, 'host-a', $1, 'example.com/runtime@sha256:x', $2) RETURNING id::text`, repo, f.clk.now()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	b := runcreds.Binding{Host: "host-a", ContainerID: "ir-s-g0"}
	root, _, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: b.Host, Owner: runcreds.Owner{ShellID: id}, ContainerID: b.ContainerID})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := f.creds.MintGateway(ctx, root.Reveal(), b, runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"git", "pdw", "secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	return id, root.Reveal(), g.Reveal()
}

func deniedFor(t *testing.T, what string, err error, want string) {
	t.Helper()
	var denied *DeniedError
	if !errors.As(err, &denied) || !strings.Contains(denied.Reason, want) {
		t.Errorf("%s: %v, want a refusal with %q", what, err, want)
	}
}

// A shell reads its own repository and those granted to the account with no approval, and never
// gets a token to write.
func TestShellGitHub(t *testing.T) {
	t.Parallel()
	f, _ := githubSetup(t)
	id, tok, gw := f.shell(t, "github.com/acme/app")
	ask := func(repo string) error {
		_, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "ir-s-g0", Repo: repo})
		return err
	}
	if err := ask("github.com/Acme/App"); err != nil {
		t.Fatalf("its own repository: %v", err)
	}
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "read"}); err != nil {
		t.Fatalf("its own repository through the gateway: %v", err)
	}
	_, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"})
	deniedFor(t, "a push", err, "land route")
	deniedFor(t, "another repository", ask("github.com/acme/lib"), "not granted")
	f.catalog(t, 1, CatalogEntry{Name: "github.com/acme/lib", Engine: "github_app", Approval: "none"})
	deniedFor(t, "one in the catalog, not granted", ask("github.com/acme/lib"), "not granted")
	grant := f.grant(t, 1, GrantSpec{Catalog: "github.com/acme/lib", PrincipalKind: "account_default"})
	if err := ask("github.com/acme/lib"); err != nil {
		t.Errorf("one granted to the account: %v", err)
	}
	if err := f.admin.RevokeGrant(ctx, 1, "owner", grant); err != nil {
		t.Fatal(err)
	}
	f.grant(t, 1, GrantSpec{Catalog: "github.com/acme/lib", PrincipalKind: "account_default", Approval: "per_run"})
	deniedFor(t, "one that needs an approval", ask("github.com/acme/lib"), "approval")

	if _, err := f.d.Owner.Exec(ctx, `UPDATE shell_sessions SET ended_at = now(), end_reason = 'exit' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := ask("github.com/acme/app"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("after its session: %v", err)
	}
	_, none, _ := f.shell(t, "")
	tok = none
	deniedFor(t, "a shell with no repository", ask("github.com/acme/app"), "not granted")
}

// Proxy secrets reach a shell only through the gateway, and only those granted to its account or
// repository that need no approval: nobody is asked for a shell.
func TestShellSecrets(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rule := json.RawMessage(`{"host":"api.example.com","methods":["GET"],"header":"Authorization: Bearer {{value}}"}`)
	for _, n := range []string{"acme/OPEN", "acme/ASKS", "acme/UNGRANTED", "acme/INSIDE"} {
		f.catalog(t, 1, CatalogEntry{Name: n, VaultItemID: "item-api", ProxyRule: rule, Sensitivity: "low"})
	}
	f.grant(t, 1, GrantSpec{Catalog: "acme/OPEN", PrincipalKind: "repo", Principal: "github.com/acme/app"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/ASKS", PrincipalKind: "account_default", Approval: "per_run"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/INSIDE", PrincipalKind: "account_default", Delivery: "exec_env"})
	_, tok, gw := f.shell(t, "github.com/acme/app")
	proxy := func(gw, name string) error {
		l, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw, Host: "host-a", Name: name})
		if err == nil && (l.Value.Reveal() != "api-value-1" || len(l.ProxyRule) == 0) {
			t.Errorf("%s: %+v", name, l)
		}
		return err
	}
	if err := proxy(gw, "acme/OPEN"); err != nil {
		t.Fatal(err)
	}
	deniedFor(t, "one that needs an approval", proxy(gw, "acme/ASKS"), "approval")
	deniedFor(t, "one not granted", proxy(gw, "acme/UNGRANTED"), "not granted")
	deniedFor(t, "one delivered into the container", proxy(gw, "acme/INSIDE"), "not to the gateway")
	_, _, elsewhere := f.shell(t, "github.com/acme/other")
	deniedFor(t, "another repository's", proxy(elsewhere, "acme/OPEN"), "not granted")
	for _, n := range []string{"acme/OPEN", "acme/INSIDE"} {
		if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "ir-s-g0", Name: n}); !errors.Is(err, errShellRoot) {
			t.Errorf("the value of %s: %v", n, err)
		}
	}
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: gw, Host: "host-a"}); err == nil {
		t.Error("an SSH session")
	}
	var asked int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_approvals`).Scan(&asked); err != nil || asked != 0 {
		t.Errorf("asked for %d approvals (%v)", asked, err)
	}
}

// A shell reads PDW when a grant of its account or repository covers it, never on standing PDW, which the
// owner gave to V2 workflows alone, and never writes to it.
func TestShellPDW(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "owner", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken}); err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Second)
	id, _, gw := f.shell(t, "github.com/acme/app")
	_, err := f.b.PDWToken(ctx, toolCall(gw, "sql"))
	deniedFor(t, "on standing read alone", err, "not granted")
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "github.com/acme/app", Access: "write"})
	tok, err := f.b.PDWToken(ctx, toolCall(gw, "sql"))
	if err != nil || tok.Access != "read" || tok.ClientName != PDWChildPrefix+"shell-"+id {
		t.Fatalf("with a grant of its repository: %+v %v", tok, err)
	}
	_, err = f.b.PDWToken(ctx, toolCall(gw, "propose_mutation"))
	deniedFor(t, "a write", err, "read")
	_, _, elsewhere := f.shell(t, "")
	_, err = f.b.PDWToken(ctx, toolCall(elsewhere, "sql"))
	deniedFor(t, "a shell in no repository", err, "not granted")
}
