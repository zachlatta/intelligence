package secretbroker

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

var pdwEntry = CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}

// pdwFixture is the broker with a pdw engine against a fake PDW, the issuer token sealed as
// account 1's root, PDW in the catalog, granted to the run's workflow and requested by the run.
type pdwFixture struct {
	fixture
	pdw *fakePDW
}

func setupPDW(t *testing.T, access string) pdwFixture {
	t.Helper()
	f := pdwFixture{fixture: setup(t)}
	f.pdw = newFakePDW(t, f.clk.now)
	f.pdw.allowed = []string{"workflow:" + f.wf}
	f.b.PDW = NewPDWEngine(PDWConfig{URL: f.pdw.srv.URL})
	if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
		t.Fatal(err)
	}
	f.catalog(t, 1, pdwEntry)
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: f.wf})
	ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: "pdw", Source: "workflow", Access: access}})
	if err != nil || len(ds) != 1 || ds[0].Status != "granted" || ds[0].Delivery != "proxy" {
		t.Fatalf("decisions %+v %v", ds, err)
	}
	return f
}

// gateway mints the run's root (hard TTL ttl; 0: 24 hours) and an igt_ with routes.
func (f pdwFixture) gateway(t *testing.T, ttl time.Duration, routes ...string) (string, runcreds.Credential, string) {
	t.Helper()
	tok, c, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: f.run},
		ContainerID: "c1", Generation: 2, HardTTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	gw, _, err := f.creds.MintGateway(ctx, tok.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c1"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	return tok.Reveal(), c, gw.Reveal()
}

func (f pdwFixture) heartbeat(t *testing.T, tok string) {
	t.Helper()
	if _, err := f.creds.Heartbeat(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}); err != nil {
		t.Fatal(err)
	}
}

func sqlCall(gw string) PDWRequest {
	return PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: "/api/tools/sql"}
}

func TestPDWMintsAChildLazilyOnTheRunsFirstCall(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	_, c, gw := f.gateway(t, 0, "pdw")
	if f.pdw.mintCount() != 0 {
		t.Fatal("minted before the first PDW call")
	}
	tok, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	m := f.pdw.lastMint()
	name := "intelligence-run-" + f.run + "-2"
	if m.Name != name || m.Scope != "agent" || m.TTL != "8h0m0s" || m.IdleTimeout != "30m0s" ||
		m.ParentPrincipal != "workflow:"+f.wf || m.Labels["run_id"] != f.run || m.Labels["workflow_id"] != f.wf || m.Labels["host"] != "host-a" {
		t.Fatalf("mint %+v", m)
	}
	if tok.ClientName != name || tok.Access != "write" || tok.BaseURL != f.pdw.srv.URL || tok.TokenID == "" || tok.CredentialID == "" {
		t.Fatalf("token %+v", tok)
	}
	if !f.pdw.use(tok.Authorization()) {
		t.Fatal("PDW refuses the minted child")
	}
	if d := tok.ExpiresAt.Sub(f.clk.now().Add(8 * time.Hour)); d > time.Second || d < -time.Second {
		t.Fatalf("expires %v, want 8 hours on", tok.ExpiresAt)
	}
	// The token goes nowhere but the response: never a row, never an event.
	for _, tbl := range []string{"derived_credentials", "secret_events", "secret_requests", "run_credentials"} {
		var n int
		if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` x WHERE strpos(to_jsonb(x)::text, $1) > 0`, tok.Token.Reveal()).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s holds the token: %d %v", tbl, n, err)
		}
	}
	if strings.Contains(tok.Token.String(), tok.Token.Reveal()) {
		t.Fatal("the token prints")
	}
	var kind, delivery, ref, root string
	var expires time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT kind, delivery, upstream_ref, run_credential_id::text, expires_at FROM derived_credentials WHERE id = $1`,
		tok.CredentialID).Scan(&kind, &delivery, &ref, &root, &expires); err != nil {
		t.Fatal(err)
	}
	if kind != "pdw_token" || delivery != "proxy" || ref != tok.TokenID || root != c.ID || !expires.Equal(tok.ExpiresAt) {
		t.Fatalf("row %s %s %s %s %v", kind, delivery, ref, root, expires)
	}
	// Later calls get the same child.
	again, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodGet, Path: "/api/tools"})
	if err != nil || again.CredentialID != tok.CredentialID || again.Token.Reveal() != tok.Token.Reveal() || f.pdw.mintCount() != 1 {
		t.Fatalf("second call %v: %d mints", err, f.pdw.mintCount())
	}
	var detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT detail FROM secret_events WHERE kind = 'mint' AND derived_credential_id = $1`, tok.CredentialID).Scan(&detail); err != nil ||
		!strings.Contains(detail, "workflow:"+f.wf) {
		t.Fatalf("mint event %q %v", detail, err)
	}
}

func TestPDWChildLastsNoLongerThanTheRunCredential(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	_, c, gw := f.gateway(t, 2*time.Hour, "pdw")
	tok, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	ttl, err := time.ParseDuration(f.pdw.lastMint().TTL)
	if err != nil || ttl > 2*time.Hour || ttl < 2*time.Hour-time.Second {
		t.Fatalf("ttl %v %v", ttl, err)
	}
	if tok.ExpiresAt.After(c.HardExpiresAt) {
		t.Fatalf("child ends %v after its root %v", tok.ExpiresAt, c.HardExpiresAt)
	}
}

func TestPDWRefreshesBeforeExpiryAndRevokesTheOldChild(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	rt, _, gw := f.gateway(t, 0, "pdw")
	first, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	// Used every 20 minutes for almost 8 hours: never idle, then close to its end.
	for range 23 {
		f.clk.add(20 * time.Minute)
		f.heartbeat(t, rt)
		tok, err := f.b.PDWToken(ctx, sqlCall(gw))
		if err != nil || tok.CredentialID != first.CredentialID {
			t.Fatalf("replaced early at %v: %v", f.clk.now(), err)
		}
		if !f.pdw.use(tok.Authorization()) {
			t.Fatal("PDW refused a live child")
		}
	}
	f.clk.add(15 * time.Minute) // 7h55m: within ten minutes of its end
	f.heartbeat(t, rt)
	next, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil || next.CredentialID == first.CredentialID || f.pdw.mintCount() != 2 {
		t.Fatalf("not refreshed: %v, %d mints", err, f.pdw.mintCount())
	}
	if !f.pdw.use(next.Authorization()) {
		t.Fatal("PDW refuses the new child")
	}
	// The old child is revoked here and then in PDW.
	if n, err := f.b.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("swept %d %v", n, err)
	}
	if !f.pdw.revoked(first.TokenID) || f.pdw.revoked(next.TokenID) {
		t.Fatal("the issuer did not revoke the old child, or revoked the new")
	}
	var result string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1`, first.CredentialID).Scan(&result); err != nil || result != "ok" {
		t.Fatalf("old child result %q %v", result, err)
	}
}

func TestPDWReMintsAfterIdleDeath(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	rt, _, gw := f.gateway(t, 0, "pdw")
	first, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(29 * time.Minute) // PDW's own idle clock is a minute coarse: past the broker's margin
	f.heartbeat(t, rt)
	second, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil || second.CredentialID == first.CredentialID {
		t.Fatalf("an idle child handed out again: %v", err)
	}
	if !f.pdw.use(second.Authorization()) {
		t.Fatal("PDW refuses the re-minted child")
	}
	// PDW refused a child the broker thought live (its idle clock ran out first): the gateway
	// says so, and gets a new one to retry with.
	third, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: "/api/tools/sql",
		Rejected: second.CredentialID})
	if err != nil || third.CredentialID == second.CredentialID || !f.pdw.use(third.Authorization()) {
		t.Fatalf("rejected child not replaced: %v", err)
	}
	// Naming an old child again does not churn the current one.
	fourth, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodGet, Path: "/api/tools", Rejected: second.CredentialID})
	if err != nil || fourth.CredentialID != third.CredentialID {
		t.Fatalf("a stale rejection replaced the current child: %v", err)
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 2 {
		t.Fatalf("swept %d %v", n, err)
	}
	if !f.pdw.revoked(first.TokenID) || !f.pdw.revoked(second.TokenID) || f.pdw.revoked(third.TokenID) {
		t.Fatal("the replaced children were not revoked in PDW")
	}
	var live int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE kind = 'pdw_token' AND revoked_at IS NULL`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("%d live PDW rows %v", live, err)
	}
}

func TestPDWAfterABrokerRestartMintsAnewAndRetiresTheOrphan(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	_, _, gw := f.gateway(t, 0, "pdw")
	first, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	f.b.PDW = NewPDWEngine(PDWConfig{URL: f.pdw.srv.URL}) // a new process holds no token
	second, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil || second.CredentialID == first.CredentialID {
		t.Fatalf("after restart: %v", err)
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 1 || !f.pdw.revoked(first.TokenID) {
		t.Fatalf("orphan not revoked: %d %v", n, err)
	}
}

func TestPDWReadAccessRefusesWrites(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "read")
	_, _, gw := f.gateway(t, 0, "pdw")
	call := func(method, path string) error {
		_, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: method, Path: path})
		return err
	}
	for _, ok := range [][2]string{{"GET", "/api/tools"}, {"POST", "/api/tools/sql"}, {"POST", "/api/tools/search"},
		{"POST", "/api/tools/context"}, {"POST", "/api/tools/feed_list"}, {"POST", "/api/tools/readme"}} {
		if err := call(ok[0], ok[1]); err != nil {
			t.Fatalf("%s %s refused: %v", ok[0], ok[1], err)
		}
	}
	tok, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil || tok.Access != "read" {
		t.Fatalf("access %q %v", tok.Access, err)
	}
	var denied *DeniedError
	for _, bad := range [][2]string{{"POST", "/api/tools/propose_mutation"}, {"POST", "/api/tools/feed_push"},
		{"POST", "/api/tools/feed_update"}, {"POST", "/api/tools/feed_rank"}, {"POST", "/api/tools/withdraw_mutation"},
		{"POST", "/api/tools/notify"}, {"POST", "/api/tools/connection_call"}, {"POST", "/api/tools/cli_authorize"},
		{"POST", "/api/tools/some_new_tool"}} {
		if err := call(bad[0], bad[1]); !errors.As(err, &denied) || !strings.Contains(err.Error(), "read") {
			t.Fatalf("%s %s: %v", bad[0], bad[1], err)
		}
	}
	if f.events(t, "deny") != 9 {
		t.Fatalf("deny events %d", f.events(t, "deny"))
	}
}

// TestPDWReadAccessTakesTheStartupReads: a run with read access follows the agents' startup, which
// reads skills through PDW's skills connection, and reads Intelligence's own state the way its guide
// says to (readme, then schema_overview and describe_table, then query), all as the pdw CLI sends
// them (POST /api/tools/<connection>__<tool>, here over the broker's socket as the gateway asks).
// Only those named read tools pass: every other connection tool (Intelligence's proposals, model
// picks, inputs, sign-off and token cards among them), their writes and connection_call stay
// refused, and a name that only starts like a read is no read.
func TestPDWReadAccessTakesTheStartupReads(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "read")
	_, _, gw := f.gateway(t, 0, "pdw")
	c := serveBroker(t, f.b)
	for _, tool := range []string{"skills__skill_read", "skills__skill_file", "skills__skill_search", "skills__skill_list",
		"intelligence__readme", "intelligence__schema_overview", "intelligence__describe_table", "intelligence__query"} {
		tok, err := c.PDW(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: "/api/tools/" + tool})
		if err != nil || tok.Access != "read" {
			t.Fatalf("%s with read access: %q %v", tool, tok.Access, err)
		}
	}
	var denied *DeniedError
	for _, tool := range []string{"skills__skill_edit", "skills__skill_create", "skills__skill_delete", "skills__skill_file_write",
		"intelligence__propose_mutation", "intelligence__withdraw_mutation", "intelligence__comment_proposal",
		"intelligence__propose_mutation_help", "intelligence__suggest_model", "intelligence__workflow_input",
		"intelligence__workflow_prefill", "intelligence__show_proposal", "intelligence__show_schedule",
		"intelligence__show_agent_token", "intelligence__show_signoff", "intelligence__connection_call",
		"intelligence__readme_x", "intelligence__describe_table2", "intelligence__schema_overview_all", "intelligence__unknown",
		"example__query", "example__readme", "example__describe_table", "example__schema_overview", "example__skill_read",
		"connection_call", "skills__skill_read_x"} {
		if _, err := c.PDW(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: "/api/tools/" + tool}); !errors.As(err, &denied) {
			t.Fatalf("%s with read access: %v, want refused", tool, err)
		}
	}
}

func TestPDWRouteTakesOnlyPDWsToolsAPI(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	_, _, gw := f.gateway(t, 0, "pdw")
	// Write access reaches the writing tools; PDW's review gate decides the mutations.
	for _, p := range []string{"/api/tools/propose_mutation", "/api/tools/feed_push"} {
		if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: "POST", Path: p}); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	var denied *DeniedError
	for _, bad := range [][2]string{{"GET", "/api/auth/tokens"}, {"POST", "/api/tokens/children"}, {"DELETE", "/api/tools/sql"},
		{"GET", "/api/tools/sql"}, {"POST", "/api/tools/a/b"}, {"POST", "/api/tools/../auth/tokens"}, {"POST", "/mcp"},
		{"POST", "/api/tools/sql%2f"}, {"POST", "api/tools/sql"}, {"POST", "/api/tools/"}} {
		if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: bad[0], Path: bad[1]}); !errors.As(err, &denied) {
			t.Fatalf("%s %s: %v", bad[0], bad[1], err)
		}
	}
}

func TestPDWGrantCanPinReadAndARequestCannotWiden(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "write")
	var grantID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM secret_grants`).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.RevokeGrant(ctx, 1, "zach", grantID); err != nil {
		t.Fatal(err)
	}
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: f.wf, Access: "read"})
	ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: "pdw", Source: "workflow", Access: "write"}})
	if err != nil || ds[0].Access != "read" {
		t.Fatalf("decisions %+v %v", ds, err)
	}
	_, _, gw := f.gateway(t, 0, "pdw")
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: "POST", Path: "/api/tools/feed_push"}); !errors.As(err, &denied) {
		t.Fatalf("a read grant let a write through: %v", err)
	}
	if _, err := f.admin.Grant(ctx, 1, "zach", GrantSpec{Catalog: "pdw", PrincipalKind: "account_default", Access: "admin"}); err == nil {
		t.Fatal("a grant took an unknown access")
	}
	if _, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: "pdw", Source: "workflow", Access: "all"}}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a request took an unknown access: %v", err)
	}
}

func TestPDWRefusals(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	rt, _, gw := f.gateway(t, 0, "pdw")
	var denied *DeniedError
	// From another host, the gateway token is nobody's.
	if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-b", Method: "GET", Path: "/api/tools"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("other host: %v", err)
	}
	// A gateway token without the pdw route.
	noRoute, _, err := f.creds.MintGateway(ctx, rt, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Routes: []string{"secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(noRoute.Reveal())); !errors.As(err, &denied) || !strings.Contains(err.Error(), "pdw route") {
		t.Fatalf("without the route: %v", err)
	}
	// A run that did not request PDW.
	otherTok, _, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: f.otherRun}, ContainerID: "c9"})
	if err != nil {
		t.Fatal(err)
	}
	otherGW, _, err := f.creds.MintGateway(ctx, otherTok.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c9"}, runcreds.GatewaySpec{Routes: []string{"pdw"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(otherGW.Reveal())); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not requested") {
		t.Fatalf("not requested: %v", err)
	}
	// Requested but not granted to that workflow.
	if _, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.otherRun}, []Requested{{Name: "pdw", Source: "workflow"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(otherGW.Reveal())); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("not granted: %v", err)
	}
	// No engine, or no issuer root: 503.
	engine := f.b.PDW
	f.b.PDW = nil
	if _, err := f.b.PDWToken(ctx, sqlCall(gw)); !errors.Is(err, ErrEngine) {
		t.Fatalf("no engine: %v", err)
	}
	f.b.PDW = engine
	if _, err := f.d.Owner.Exec(ctx, `DELETE FROM secret_broker_roots`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(gw)); !errors.Is(err, ErrEngine) {
		t.Fatalf("no issuer: %v", err)
	}
	// PDW down: a 502-class error, never a token.
	if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
		t.Fatal(err)
	}
	f.pdw.set(func(p *fakePDW) { p.refuseAll = true })
	if _, err := f.b.PDWToken(ctx, sqlCall(gw)); !errors.Is(err, ErrPDW) {
		t.Fatalf("PDW down: %v", err)
	}
	var rows int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE kind = 'pdw_token'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d rows for failed mints", rows)
	}
}

func TestPDWMintsWithoutAPrincipalTheIssuerMayNotAssert(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	f.pdw.set(func(p *fakePDW) { p.allowed = nil })
	_, _, gw := f.gateway(t, 0, "pdw")
	tok, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil || !f.pdw.use(tok.Authorization()) {
		t.Fatalf("mint without principal: %v", err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "" || f.pdw.mintCount() != 1 {
		t.Fatalf("mint %+v (%d)", m, f.pdw.mintCount())
	}
	var detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT detail FROM secret_events WHERE kind = 'mint' AND derived_credential_id = $1`, tok.CredentialID).Scan(&detail); err != nil ||
		!strings.Contains(detail, "no principal") {
		t.Fatalf("mint event %q %v", detail, err)
	}
}

func TestPDWCascadeRevokesThroughTheIssuerWithRetry(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	rt, _, gw := f.gateway(t, 0, "pdw")
	tok, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	f.pdw.set(func(p *fakePDW) { p.failNext = 2 })
	if err := f.creds.Revoke(ctx, rt, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, "container_exit"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(gw)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a revoked run still gets PDW: %v", err)
	}
	result := func() string {
		var r string
		if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1 AND revoked_at IS NOT NULL`, tok.CredentialID).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	// The issuer fails: the row waits, and the broker does not hammer PDW.
	if n, err := f.b.Sweep(ctx); err != nil || n != 0 || result() != "" {
		t.Fatalf("swept %d %v %q", n, err, result())
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 0 || f.pdw.revoked(tok.TokenID) {
		t.Fatalf("retried at once: %d %v", n, err)
	}
	f.clk.add(time.Minute)
	if n, err := f.b.Sweep(ctx); err != nil || n != 0 || result() != "" { // second failure
		t.Fatalf("second try %d %v", n, err)
	}
	f.clk.add(5 * time.Minute)
	if n, err := f.b.Sweep(ctx); err != nil || n != 1 || result() != "ok" || !f.pdw.revoked(tok.TokenID) {
		t.Fatalf("third try %d %v %q", n, err, result())
	}
	var detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT detail FROM secret_events WHERE kind = 'revoke' AND derived_credential_id = $1`, tok.CredentialID).Scan(&detail); err != nil ||
		!strings.Contains(detail, "container_exit") {
		t.Fatalf("revoke event %q %v", detail, err)
	}
}

func TestPDWRevocationThatNeverLandsEndsAtTheChildsExpiry(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	rt, _, gw := f.gateway(t, time.Hour, "pdw")
	tok, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil {
		t.Fatal(err)
	}
	f.pdw.set(func(p *fakePDW) { p.failNext = 1000 })
	if err := f.creds.Revoke(ctx, rt, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, "manual"); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := f.b.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		f.clk.add(15 * time.Minute)
	}
	var r string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1`, tok.CredentialID).Scan(&r); err != nil || r != "already_expired" {
		t.Fatalf("result %q %v", r, err)
	}
}

func TestPDWCatalogEntries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	for _, bad := range []CatalogEntry{
		{Name: "pdw", Engine: "pdw", VaultItemID: "item-api"},
		{Name: "pdw", Engine: "pdw", DeliveryDefault: "exec_env"},
		{Name: "pdw", Engine: "pdw", ProxyRule: []byte(`{"host":"pdw.example.com","header":"Authorization: Bearer {{value}}"}`)},
		{Name: "pdw", Engine: "pdw", Approval: "per_use"},
		{Name: "pdw", Engine: "pdw", Sensitivity: "spend"},
		{Name: "pdw", Engine: "github_app"},
	} {
		var in *InputError
		if _, err := f.admin.CreateCatalog(ctx, 1, "zach", bad); !errors.As(err, &in) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	f.catalog(t, 1, pdwEntry)
	if _, err := f.admin.CreateCatalog(ctx, 1, "zach", CatalogEntry{Name: "pdw-2", Engine: "pdw"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second PDW entry: %v", err)
	}
	f.catalog(t, 2, pdwEntry)
	// A static entry still needs its vault item.
	var in *InputError
	if _, err := f.admin.CreateCatalog(ctx, 1, "zach", CatalogEntry{Name: "x", DeliveryDefault: "exec_env"}); !errors.As(err, &in) {
		t.Fatalf("static without item: %v", err)
	}
	// Engine pdw takes no fetch into a container.
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default"})
	f.request(t, 1, f.run, "pdw")
	tok, _ := f.mint(t, 1, f.run, "c1")
	var denied *DeniedError
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "pdw"}); !errors.As(err, &denied) {
		t.Fatalf("container fetch of PDW: %v", err)
	}
}

func TestPDWOverTheSocket(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "read")
	_, _, gw := f.gateway(t, 0, "pdw")
	c := serveBroker(t, f.b)
	tok, err := c.PDW(ctx, sqlCall(gw))
	if err != nil || tok.Access != "read" || tok.ClientName == "" || !f.pdw.use(tok.Authorization()) {
		t.Fatalf("over the socket: %+v %v", tok, err)
	}
	var denied *DeniedError
	if _, err := c.PDW(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: "POST", Path: "/api/tools/feed_push"}); !errors.As(err, &denied) {
		t.Fatalf("write over the socket: %v", err)
	}
	if _, err := c.PDW(ctx, PDWRequest{GatewayToken: gw, Host: "host-b", Method: "GET", Path: "/api/tools"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("other host over the socket: %v", err)
	}
}

func TestPDWAllows(t *testing.T) {
	t.Parallel()
	if err := PDWAllows("read", "GET", "/api/tools"); err != nil {
		t.Fatal(err)
	}
	if err := PDWAllows("write", "POST", "/api/tools/feed_push"); err != nil {
		t.Fatal(err)
	}
	if err := PDWAllows("read", "POST", "/api/tools/feed_push"); err == nil {
		t.Fatal("read allowed feed_push")
	}
	if err := PDWAllows("", "POST", "/api/tools/sql"); err == nil {
		t.Fatal("no access allowed a call")
	}
}

// The legacy accesses keep what they always reached: read the read tools, write every tool.
func TestPDWAllowsLegacyAccessUnchanged(t *testing.T) {
	t.Parallel()
	for _, tool := range pdwReadTools {
		if err := PDWAllows("read", "POST", "/api/tools/"+tool); err != nil {
			t.Fatalf("read %s: %v", tool, err)
		}
	}
	for _, tool := range []string{"skills__skill_write", "skills__skill_delete", "propose_mutation", "connection_call", "notify"} {
		if err := PDWAllows("write", "POST", "/api/tools/"+tool); err != nil {
			t.Fatalf("write %s: %v", tool, err)
		}
		if err := PDWAllows("read", "POST", "/api/tools/"+tool); err == nil {
			t.Fatalf("read reached %s", tool)
		}
	}
}

// A bot's capability profile reaches exactly its capabilities' tools: the shared skill library
// stays read-only unless skills_write is granted on its own.
func TestPDWAllowsCapabilitiesBotProfile(t *testing.T) {
	t.Parallel()
	caps := []string{"pdw_read", "skills_read", "pdw_propose_mutation", "pdw_notify"}
	call := func(tool string) error { return PDWAllowsCapabilities(caps, "POST", "/api/tools/"+tool) }
	if err := PDWAllowsCapabilities(caps, "GET", "/api/tools"); err != nil {
		t.Fatalf("tool list: %v", err)
	}
	for _, tool := range []string{"sql", "search", "query", "context", "feed_list", "intelligence__query",
		"skills__skill_read", "skills__skill_search", "skills__skill_list", "skills__skill_file", "skills__knowledge_search",
		"skills__skill_history", "skills__skill_stats", "propose_mutation", "withdraw_mutation", "notify"} {
		if err := call(tool); err != nil {
			t.Errorf("%s refused: %v", tool, err)
		}
	}
	var denied *DeniedError
	for _, tool := range []string{"skills__skill_write", "skills__skill_edit", "skills__skill_delete", "skills__skill_reindex",
		"skills__skill_operations", "connection_call", "feed_push", "feed_update", "zrl_bot_email_control__send_email",
		"zrl_bot_email_control__get_message", "intelligence__propose_mutation", "github__create_issue", "skills__skill_read_x",
		"skills__", "Sql"} {
		err := call(tool)
		if !errors.As(err, &denied) {
			t.Errorf("%s allowed (%v)", tool, err)
		}
	}
	if err := call("skills__skill_write"); err == nil || !strings.Contains(err.Error(), "skills_write") {
		t.Errorf("skill_write's refusal should name the capability it lacks: %v", err)
	}
	// Only PDW's tools API: no other method or path, whatever the capabilities.
	for _, mp := range [][2]string{{"GET", "/api/tools/sql"}, {"DELETE", "/api/tools/sql"}, {"POST", "/api/tokens/children"},
		{"POST", "/api/tools/../tokens"}, {"POST", "/api/tools/sql/x"}, {"POST", "/api/tools"}} {
		if err := PDWAllowsCapabilities(caps, mp[0], mp[1]); err == nil {
			t.Errorf("%s %s allowed", mp[0], mp[1])
		}
	}
}

func TestPDWAllowsCapabilitiesEachCapability(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ allows, refuses []string }{
		"pdw_read": {allows: []string{"sql", "search", "readme", "intelligence__query"},
			refuses: []string{"skills__skill_read", "notify", "propose_mutation"}},
		"skills_read": {allows: []string{"skills__skill_read", "skills__knowledge_search"},
			refuses: []string{"sql", "skills__skill_write"}},
		"pdw_propose_mutation": {allows: []string{"propose_mutation", "withdraw_mutation"},
			refuses: []string{"sql", "notify", "intelligence__propose_mutation"}},
		"pdw_notify":    {allows: []string{"notify"}, refuses: []string{"feed_push"}},
		"pdw_feed_push": {allows: []string{"feed_push", "feed_update"}, refuses: []string{"notify", "feed_list"}},
		"zrl_bot_email": {allows: []string{"zrl_bot_email_control__get_thread", "zrl_bot_email_control__reply_to_message",
			"zrl_bot_email_control__search_messages"},
			refuses: []string{"zrl_bot_email_control__send_email", "zrl_bot_email_control__trash_thread",
				"zrl_bot_email_control__delete_messages_permanently", "zrl_bot_email_control__create_filter", "sql"}},
		"skills_write": {allows: []string{"skills__skill_write", "skills__skill_edit", "skills__skill_delete", "skills__skill_reindex"},
			refuses: []string{"skills__skill_read", "sql"}},
	}
	for c, tc := range cases {
		for _, tool := range tc.allows {
			if err := PDWAllowsCapabilities([]string{c}, "POST", "/api/tools/"+tool); err != nil {
				t.Errorf("%s: %s refused: %v", c, tool, err)
			}
		}
		for _, tool := range tc.refuses {
			if err := PDWAllowsCapabilities([]string{c}, "POST", "/api/tools/"+tool); err == nil {
				t.Errorf("%s: %s allowed", c, tool)
			}
		}
	}
	if len(cases) != len(PDWCapabilities) {
		t.Fatalf("every capability is tested: %v", PDWCapabilities)
	}
	// No capability, or only ones the broker does not know: nothing, not even the tool list.
	for _, caps := range [][]string{nil, {}, {"write"}, {"read"}, {"all"}, {""}} {
		if err := PDWAllowsCapabilities(caps, "GET", "/api/tools"); err == nil {
			t.Errorf("%q reached the tool list", caps)
		}
		if err := PDWAllowsCapabilities(caps, "POST", "/api/tools/sql"); err == nil {
			t.Errorf("%q reached sql", caps)
		}
	}
	// An unknown capability beside known ones widens nothing.
	if err := PDWAllowsCapabilities([]string{"pdw_read", "skills_write_all"}, "POST", "/api/tools/skills__skill_write"); err == nil {
		t.Fatal("an unknown capability reached skill_write")
	}
}

func TestParsePDWCapabilities(t *testing.T) {
	t.Parallel()
	got, err := ParsePDWCapabilities([]string{" skills_read", "pdw_read", "skills_read"})
	if err != nil || strings.Join(got, ",") != "pdw_read,skills_read" {
		t.Fatalf("got %v %v", got, err)
	}
	if got, err := ParsePDWCapabilities(nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nil: %#v %v", got, err)
	}
	for _, bad := range [][]string{{"read"}, {"write"}, {"pdw_read", "everything"}, {"PDW_READ"}} {
		if _, err := ParsePDWCapabilities(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	// The broker's intersection: a turn keeps what it started with and what the bot still has.
	if got := IntersectPDWCapabilities([]string{"pdw_read", "pdw_notify", "skills_write"}, []string{"pdw_notify", "pdw_read", "skills_read"}); strings.Join(got, ",") != "pdw_notify,pdw_read" {
		t.Fatalf("intersection %v", got)
	}
}

// serveBroker serves b on a socket for the test and returns a client of it.
func serveBroker(t *testing.T, b *Broker) *Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "b.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(srvCtx, b, ln, "test") }()
	t.Cleanup(func() { stop(); <-done })
	return NewClient(path)
}

func TestParseConfigPDW(t *testing.T) {
	t.Parallel()
	parse := func(url string) (Config, error) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return ParseConfig(fs, nil, env(map[string]string{"BROKER_DATABASE_URL": "postgres://broker@db/app",
			"BROKER_SEALING_KEY": sealingKey(), "BROKER_PDW_URL": url}))
	}
	if c, err := parse(""); err != nil || c.PDW != nil {
		t.Fatalf("unset: %+v %v", c.PDW, err)
	}
	for _, ok := range []string{"https://pdw.example.com", "https://pdw.example.com/", "http://127.0.0.1:8080"} {
		if c, err := parse(ok); err != nil || c.PDW == nil || strings.HasSuffix(c.PDW.URL, "/") {
			t.Fatalf("%s: %+v %v", ok, c.PDW, err)
		}
	}
	for _, bad := range []string{"http://pdw.example.com", "pdw.example.com", "https://pdw.example.com/api?x=1", "https://someone@example.com"} {
		if _, err := parse(bad); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}
