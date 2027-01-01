package secretbroker

import (
	"errors"
	"testing"
)

func (f fixture) personal(t *testing.T) (string, string, string) {
	t.Helper()
	id, tok, gw := f.shell(t, "github.com/acme/app")
	if _, err := f.d.Owner.Exec(ctx, `WITH b AS (INSERT INTO boxes(account_id,owner_kind,request_id,repo,image,created_by_host)
 VALUES(1,'personal',gen_random_uuid(),'github.com/acme/app','example.com/runtime@sha256:x','host-a') RETURNING id)
 UPDATE shell_sessions SET box_id=b.id,generation=1 FROM b WHERE shell_sessions.id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return id, tok, gw
}

func TestPersonalBoxGit(t *testing.T) {
	t.Parallel()
	f, _ := githubSetup(t)
	_, tok, gw := f.personal(t)
	req := GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/lib", Profile: "read"}
	if _, err := f.b.GitHubProxy(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Profile = "land"
	if _, err := f.b.GitHubProxy(ctx, req); err == nil {
		t.Error("push allowed")
	}
	if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "ir-s-g0", Repo: "github.com/acme/app"}); !errors.Is(err, errShellRoot) {
		t.Errorf("helper: %v", err)
	}
}

func TestPersonalBoxProxy(t *testing.T) {
	t.Parallel()
	f := setup(t)
	spec := proxySpec()
	f.vault.item(spec.VaultItemID, "api-value-1", nil)
	if _, err := f.admin.RegisterProxySecret(ctx, 1, "owner", spec); err != nil {
		t.Fatal(err)
	}
	id, tok, gw := f.personal(t)
	if err := f.proxyFor(t, gw, spec.Name, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "ir-s-g0", Name: spec.Name}); !errors.Is(err, errShellRoot) {
		t.Error(err)
	}
	f.endShell(t, id)
	if err := f.proxyFor(t, gw, spec.Name, ""); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("after stop %v", err)
	}
}

func TestPersonalBoxPDW(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	id, _, gw := f.personal(t)
	if tok, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); err != nil || tok.Access != "read" {
		t.Fatalf("read: %v", err)
	}
	_, err := f.b.PDWToken(ctx, toolCall(gw, "propose_mutation"))
	deniedFor(t, "write", err, "read")
	var count int
	if err := f.d.Owner.QueryRow(ctx, "SELECT count(*) FROM secret_approvals WHERE shell_id=$1", id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("approval count %d %v", count, err)
	}
}
