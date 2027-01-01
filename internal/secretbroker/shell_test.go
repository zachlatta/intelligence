package secretbroker

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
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

// pendingOf is the approval that err waits on.
func pendingOf(t *testing.T, what string, err error) string {
	t.Helper()
	var p *PendingError
	if !errors.As(err, &p) || p.ApprovalID == "" {
		t.Fatalf("%s: %v, want it to wait for an approval", what, err)
	}
	return p.ApprovalID
}

func (f fixture) endShell(t *testing.T, id string) {
	t.Helper()
	if _, err := f.d.Owner.Exec(ctx, `UPDATE shell_sessions SET ended_at = now(), end_reason = 'exit' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) proxyFor(t *testing.T, gw, name, approval string) error {
	t.Helper()
	l, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw, Host: "host-a", Name: name, ApprovalID: approval})
	if err == nil && (l.Value.Reveal() != "api-value-1" || len(l.ProxyRule) == 0) {
		t.Errorf("%s: %+v", name, l)
	}
	return err
}

// A secret registered on the account page, granted to nobody, reaches the one shell that the owner says
// yes to, through the gateway alone, until that shell ends.
func TestShellAsksForARegisteredProxySecret(t *testing.T) {
	t.Parallel()
	f := setup(t)
	spec := proxySpec()
	f.vault.item(spec.VaultItemID, "api-value-1", nil)
	if _, err := f.admin.RegisterProxySecret(ctx, 1, "owner", spec); err != nil {
		t.Fatal(err)
	}
	a, tokA, gwA := f.shell(t, "github.com/acme/app")
	_, _, gwB := f.shell(t, "github.com/acme/app")
	ask := pendingOf(t, "before the yes", f.proxyFor(t, gwA, spec.Name, ""))
	if again := pendingOf(t, "asked again", f.proxyFor(t, gwA, spec.Name, "")); again != ask {
		t.Errorf("asked twice: %s and %s", ask, again)
	}
	if err := f.admin.DecideApproval(ctx, 2, "another", ask, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("another account's yes: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "owner", ask, true); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.proxyFor(t, gwA, spec.Name, ""); err != nil {
			t.Fatalf("after the yes: %v", err)
		}
	}
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tokA, Host: "host-a", ContainerID: "ir-s-g0", Name: spec.Name}); !errors.Is(err, errShellRoot) {
		t.Errorf("its value into the container: %v", err)
	}

	// The other shell, in the same repository, has its own question, and the first one's yes is none for it.
	other := pendingOf(t, "another shell", f.proxyFor(t, gwB, spec.Name, ""))
	if other == ask {
		t.Fatal("two shells share an approval")
	}
	pendingOf(t, "another shell with the first one's approval", f.proxyFor(t, gwB, spec.Name, ask))
	if err := f.admin.DecideApproval(ctx, 1, "owner", other, false); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a no stands: it is not asked again
		deniedFor(t, "after the no", f.proxyFor(t, gwB, spec.Name, ""), "denied for this shell")
	}
	if err := f.admin.DecideApproval(ctx, 1, "owner", other, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("a yes after the no: %v", err)
	}
	if err := f.proxyFor(t, gwA, spec.Name, ""); err != nil {
		t.Errorf("the first shell after the other's no: %v", err)
	}

	// Its host slept until the credential ended: a new one is the same shell's, and the yes still holds.
	f.clk.add(runcreds.DefaultIdleTimeout + time.Minute)
	if err := f.proxyFor(t, gwA, spec.Name, ""); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("with the credential ended: %v", err)
	}
	b := runcreds.Binding{Host: "host-a", ContainerID: "ir-s-g0"}
	root, _, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: b.Host, Owner: runcreds.Owner{ShellID: a}, ContainerID: b.ContainerID})
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := f.creds.MintGateway(ctx, root.Reveal(), b, runcreds.GatewaySpec{Routes: []string{"secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	gwA = again.Reveal()
	if err := f.proxyFor(t, gwA, spec.Name, ""); err != nil {
		t.Errorf("after the sleep: %v", err)
	}

	f.endShell(t, a)
	if err := f.proxyFor(t, gwA, spec.Name, ""); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("after its shell ended: %v", err)
	}
	if _, _, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{ShellID: a}, ContainerID: "ir-s-g0"}); !errors.Is(err, runcreds.ErrEnded) {
		t.Errorf("a new credential for the ended shell: %v", err)
	}
}

// What a shell still waits for as it ends is no decision any more, and a yes that races the end opens nothing.
func TestShellApprovalEndsWithItsShell(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, CatalogEntry{Name: "acme/KEY", VaultItemID: "item-api", ProxyRule: json.RawMessage(`{"host":"api.example.com","header":"X-Key: {{value}}"}`)})
	id, _, gw := f.shell(t, "")
	ask := pendingOf(t, "asked", f.proxyFor(t, gw, "acme/KEY", ""))
	status := func() (s string, actionable bool) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT effective_status, actionable FROM shell_approval_status WHERE id = $1`, ask).Scan(&s, &actionable); err != nil {
			t.Fatal(err)
		}
		return s, actionable
	}
	if s, open := status(); s != "pending" || !open {
		t.Errorf("open: %s %v", s, open)
	}
	f.endShell(t, id)
	for _, yes := range []bool{true, false} {
		if err := f.admin.DecideApproval(ctx, 1, "owner", ask, yes); !errors.Is(err, ErrShellEnded) {
			t.Errorf("decided %v after the end: %v", yes, err)
		}
	}
	if s, open := status(); s != "session_ended" || open {
		t.Errorf("ended: %s %v", s, open)
	}

	// At the same moment: whichever is first, the ended shell gets nothing.
	for range 10 {
		id, _, gw := f.shell(t, "")
		ask := pendingOf(t, "asked", f.proxyFor(t, gw, "acme/KEY", ""))
		decided := make(chan error, 1)
		go func() { decided <- f.admin.DecideApproval(ctx, 1, "owner", ask, true) }()
		f.endShell(t, id)
		if err := <-decided; err != nil && !errors.Is(err, ErrShellEnded) {
			t.Fatal(err)
		}
		if err := f.proxyFor(t, gw, "acme/KEY", ""); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("an ended shell: %v", err)
		}
	}
}

// Two commands that ask at once make one question.
func TestShellAsksOnceForTwoCommands(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, CatalogEntry{Name: "acme/KEY", VaultItemID: "item-api", ProxyRule: json.RawMessage(`{"host":"api.example.com","header":"X-Key: {{value}}"}`)})
	_, _, gw := f.shell(t, "")
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- f.proxyFor(t, gw, "acme/KEY", "") }()
	}
	seen := map[string]bool{}
	for range cap(errs) {
		seen[pendingOf(t, "asked at once", <-errs)] = true
	}
	if len(seen) != 1 {
		t.Errorf("%d approvals", len(seen))
	}
}

// Grants still count: one with no approval needs no question, a stricter one keeps its own, and one that
// delivers into a container, an unknown name or a repository is refused without asking.
func TestShellSecretsFollowTheirGrants(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rule := json.RawMessage(`{"host":"api.example.com","methods":["GET"],"header":"Authorization: Bearer {{value}}"}`)
	for _, n := range []string{"acme/OPEN", "acme/SPEND", "acme/INSIDE", "acme/LOW"} {
		f.catalog(t, 1, CatalogEntry{Name: n, VaultItemID: "item-api", ProxyRule: rule, Sensitivity: "low"})
	}
	f.catalog(t, 1, CatalogEntry{Name: "github.com/acme/lib", Engine: "github_app", Approval: "none"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/OPEN", PrincipalKind: "repo", Principal: "github.com/acme/app"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/SPEND", PrincipalKind: "account_default", Approval: "per_use"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/INSIDE", PrincipalKind: "account_default", Delivery: "exec_env"})
	id, _, gw := f.shell(t, "github.com/acme/app")
	if err := f.proxyFor(t, gw, "acme/OPEN", ""); err != nil {
		t.Fatal(err)
	}
	deniedFor(t, "one delivered into the container", f.proxyFor(t, gw, "acme/INSIDE", ""), "exec_env")
	deniedFor(t, "an unknown one", f.proxyFor(t, gw, "acme/NONE", ""), "not in the secret catalog")
	deniedFor(t, "a repository", f.proxyFor(t, gw, "github.com/acme/lib", ""), "not a proxy secret")
	pendingOf(t, "a low one that nobody granted", f.proxyFor(t, gw, "acme/LOW", ""))
	_, _, elsewhere := f.shell(t, "github.com/acme/other")
	pendingOf(t, "another repository's", f.proxyFor(t, elsewhere, "acme/OPEN", ""))

	use := pendingOf(t, "one use", f.proxyFor(t, gw, "acme/SPEND", ""))
	if err := f.admin.DecideApproval(ctx, 1, "owner", use, true); err != nil {
		t.Fatal(err)
	}
	if err := f.proxyFor(t, gw, "acme/SPEND", use); err != nil {
		t.Fatalf("the approved use: %v", err)
	}
	if next := pendingOf(t, "the next use", f.proxyFor(t, gw, "acme/SPEND", "")); next == use {
		t.Error("one yes for two uses")
	}
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: gw, Host: "host-a"}); err == nil {
		t.Error("an SSH session")
	}

	got, err := f.b.Evaluate(ctx, 1, Owner{ShellID: id}, []Requested{{Name: "acme/OPEN"}, {Name: "acme/LOW"}, {Name: "acme/SPEND"}, {Name: "acme/INSIDE"}, {Name: "acme/NONE"}})
	if err != nil {
		t.Fatal(err)
	}
	var statuses []string
	for _, d := range got {
		statuses = append(statuses, d.Status)
	}
	if want := "granted awaiting_approval per_use denied unknown"; strings.Join(statuses, " ") != want {
		t.Errorf("as it opens: %v, want %s", statuses, want)
	}
	if _, err := f.b.Evaluate(ctx, 2, Owner{ShellID: id}, []Requested{{Name: "acme/OPEN"}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("for another account: %v", err)
	}
}

// A shell reads PDW once its owner says yes to it, or when a grant of its account or repository covers it.
// Standing PDW, which the owner gave to V2 workflows, is no yes to a shell. It never writes.
func TestShellPDW(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "owner", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken}); err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Second)
	id, _, gw := f.shell(t, "github.com/acme/app")
	_, _, other := f.shell(t, "github.com/acme/app")
	ds, err := f.b.Evaluate(ctx, 1, Owner{ShellID: id}, []Requested{{Name: "pdw"}})
	if err != nil || len(ds) != 1 || ds[0].Status != "awaiting_approval" || ds[0].Access != "read" {
		t.Fatalf("as it opens: %+v %v", ds, err)
	}
	_, err = f.b.PDWToken(ctx, toolCall(gw, "sql"))
	if ask := pendingOf(t, "on standing read alone", err); ask != ds[0].ApprovalID {
		t.Errorf("asked twice: %s and %s", ask, ds[0].ApprovalID)
	}
	if err := f.admin.DecideApproval(ctx, 1, "owner", ds[0].ApprovalID, true); err != nil {
		t.Fatal(err)
	}
	tok, err := f.b.PDWToken(ctx, toolCall(gw, "sql"))
	if err != nil || tok.Access != "read" || tok.ClientName != PDWChildPrefix+"shell-"+id {
		t.Fatalf("after the yes: %+v %v", tok, err)
	}
	_, err = f.b.PDWToken(ctx, toolCall(gw, "propose_mutation"))
	deniedFor(t, "a write", err, "read")
	_, err = f.b.PDWToken(ctx, toolCall(other, "sql"))
	if err := f.admin.DecideApproval(ctx, 1, "owner", pendingOf(t, "another shell", err), false); err != nil {
		t.Fatal(err)
	}
	_, err = f.b.PDWToken(ctx, toolCall(other, "sql"))
	deniedFor(t, "another shell after the no", err, "denied for this shell")
	f.endShell(t, id)
	if _, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("after its shell ended: %v", err)
	}

	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "github.com/acme/lib", Access: "write"})
	_, _, granted := f.shell(t, "github.com/acme/lib")
	if tok, err := f.b.PDWToken(ctx, toolCall(granted, "sql")); err != nil || tok.Access != "read" {
		t.Errorf("with a grant of its repository: %+v %v", tok, err)
	}
}

// PDW in the catalog with no engine or no issuer behind it is no question for the owner: a yes would open
// nothing. A shell hears that it is not available, and may ask once it is configured.
func TestShellPDWThatIsNotConfigured(t *testing.T) {
	t.Parallel()
	for name, unconfigure := range map[string]func(*testing.T, pdwFixture){
		"no engine": func(_ *testing.T, f pdwFixture) { f.b.PDW = nil },
		"no issuer": func(t *testing.T, f pdwFixture) {
			if _, err := f.d.Owner.Exec(ctx, `DELETE FROM secret_broker_roots WHERE name = $1`, PDWRootName); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setupPDW(t, "")
			engine := f.b.PDW
			f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "github.com/acme/lib"})
			asks, _, asksGW := f.shell(t, "github.com/acme/app")
			granted, _, grantedGW := f.shell(t, "github.com/acme/lib")
			opening := func(id string) string {
				t.Helper()
				ds, err := f.b.Evaluate(ctx, 1, Owner{ShellID: id}, []Requested{{Name: "pdw"}})
				if err != nil || len(ds) != 1 {
					t.Fatalf("%+v %v", ds, err)
				}
				return ds[0].Status
			}
			asked := func() (n int) {
				t.Helper()
				if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_approvals WHERE shell_id IS NOT NULL`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			unconfigure(t, f)
			for id, gw := range map[string]string{asks: asksGW, granted: grantedGW} {
				if got := opening(id); got != "unavailable" {
					t.Errorf("as it opens: %q", got)
				}
				if _, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); !errors.Is(err, ErrEngine) {
					t.Errorf("a call: %v", err)
				}
			}
			if n := asked(); n != 0 {
				t.Errorf("asked the owner %d times for what does not work", n)
			}

			f.b.PDW = engine
			if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
				t.Fatal(err)
			}
			if a, g := opening(asks), opening(granted); a != "awaiting_approval" || g != "granted" || asked() != 1 {
				t.Errorf("configured: %q and %q, asked %d times", a, g, asked())
			}
			_, err := f.b.PDWToken(ctx, toolCall(asksGW, "sql"))
			if err := f.admin.DecideApproval(ctx, 1, "owner", pendingOf(t, "configured", err), true); err != nil {
				t.Fatal(err)
			}
			unconfigure(t, f) // after the yes
			if _, err := f.b.PDWToken(ctx, toolCall(asksGW, "sql")); !errors.Is(err, ErrEngine) || opening(asks) != "unavailable" {
				t.Errorf("approved, then not configured: %v", err)
			}
		})
	}
}

// Of two grants for one repository under its different names, the stricter decides, in whichever order the
// database gives them. A repository's grant still goes before the account's, and a lone one is as it is.
func TestShellTakesTheStricterRepositoryGrant(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rule := json.RawMessage(`{"host":"api.example.com","header":"X-Key: {{value}}"}`)
	type g = GrantSpec
	repo := func(principal, approval, delivery string) g {
		return g{PrincipalKind: "repo", Principal: principal, Approval: approval, Delivery: delivery}
	}
	account := func(approval string) g { return g{PrincipalKind: "account_default", Approval: approval} }
	n := 0
	for what, c := range map[string]struct {
		grants []g
		want   string // "", waits or refused
	}{
		"short name open, full name asks": {[]g{repo("app", "none", ""), repo("github.com/acme/app", "per_run", "")}, "waits"},
		"full name open, short name asks": {[]g{repo("github.com/acme/app", "none", ""), repo("app", "per_run", "")}, "waits"},
		"clone URL asks":                  {[]g{repo("github.com/acme/app", "none", ""), repo("https://github.com/acme/app", "per_run", "")}, "waits"},
		"clone URL as GitHub writes it":   {[]g{repo("github.com/acme/app", "none", ""), repo("https://github.com/Acme/App", "per_run", "")}, "waits"},
		"one delivers into a container":   {[]g{repo("github.com/acme/app", "none", ""), repo("app", "none", "exec_env")}, "refused"},
		"both open":                       {[]g{repo("github.com/acme/app", "none", ""), repo("app", "none", "")}, ""},
		"another repository asks":         {[]g{repo("github.com/acme/app", "none", ""), repo("github.com/acme/lib", "per_run", "")}, ""},
		"the account asks":                {[]g{repo("github.com/acme/app", "none", ""), account("per_run")}, ""},
		"the repository asks":             {[]g{account("none"), repo("github.com/acme/app", "per_run", "")}, "waits"},
		"the account alone":               {[]g{account("none")}, ""},
	} {
		for _, turned := range []bool{false, true} {
			n++
			name := "acme/KEY" + strconv.Itoa(n)
			f.catalog(t, 1, CatalogEntry{Name: name, VaultItemID: "item-api", ProxyRule: rule, Sensitivity: "low"})
			grants := slices.Clone(c.grants)
			if turned {
				slices.Reverse(grants)
			}
			for _, x := range grants {
				x.Catalog = name
				f.grant(t, 1, x)
			}
			_, _, gw := f.shell(t, "github.com/acme/app")
			err := f.proxyFor(t, gw, name, "")
			var pending *PendingError
			var denied *DeniedError
			got := ""
			switch {
			case errors.As(err, &pending):
				got = "waits"
			case errors.As(err, &denied):
				got = "refused"
			case err != nil:
				got = err.Error()
			}
			if got != c.want {
				t.Errorf("%s (turned round: %v): %q, want %q", what, turned, got, c.want)
			}
		}
	}
}

// A no to one use stands for the shell, for an entry that asks for each use too. Another shell may ask, and a
// workflow's run asks again after a no as it always has.
func TestShellDenialOfOneUseStands(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, CatalogEntry{Name: "acme/SPEND", VaultItemID: "item-api", Sensitivity: "spend", ProxyRule: json.RawMessage(`{"host":"api.example.com","header":"X-Key: {{value}}"}`)})
	f.grant(t, 1, GrantSpec{Catalog: "acme/SPEND", PrincipalKind: "account_default"})
	decide := func(id string, yes bool) {
		t.Helper()
		if err := f.admin.DecideApproval(ctx, 1, "owner", id, yes); err != nil {
			t.Fatal(err)
		}
	}
	_, _, gw := f.shell(t, "")
	use := pendingOf(t, "the first use", f.proxyFor(t, gw, "acme/SPEND", ""))
	decide(use, true)
	if err := f.proxyFor(t, gw, "acme/SPEND", ""); err != nil {
		t.Fatal(err)
	}
	no := pendingOf(t, "the second use", f.proxyFor(t, gw, "acme/SPEND", ""))
	decide(no, false)
	for _, approval := range []string{"", no, ""} {
		deniedFor(t, "after the no, with approval "+approval, f.proxyFor(t, gw, "acme/SPEND", approval), "denied")
	}
	var asked int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_approvals WHERE status = 'pending'`).Scan(&asked); err != nil || asked != 0 {
		t.Errorf("asked %d times more after the no (%v)", asked, err)
	}
	_, _, other := f.shell(t, "")
	decide(pendingOf(t, "another shell", f.proxyFor(t, other, "acme/SPEND", "")), true)
	if err := f.proxyFor(t, other, "acme/SPEND", ""); err != nil {
		t.Errorf("another shell after its yes: %v", err)
	}

	f.request(t, 1, f.run, "acme/SPEND")
	tok, _ := f.mint(t, 1, f.run, "c1")
	runGW := f.gateway(t, tok, "c1", "secrets")
	first := pendingOf(t, "a run", f.proxyFor(t, runGW, "acme/SPEND", ""))
	decide(first, false)
	if again := pendingOf(t, "a run after a no", f.proxyFor(t, runGW, "acme/SPEND", "")); again == first {
		t.Error("the run's denied request is still the one it waits on")
	}
}
