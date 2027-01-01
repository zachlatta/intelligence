package runcreds

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// gatewayFor mints a root for the run in container c and an igt_ from it with spec.
func (f fixture) gatewayFor(t *testing.T, run, c string, spec GatewaySpec) (Secret, Gateway, error) {
	t.Helper()
	tok, _ := f.mint(t, Owner{RunID: run}, c, 0)
	return f.s.MintGateway(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: c}, spec)
}

// succeeded adds a succeeded run of run's workflow that used tokens through the gateway.
func (f fixture) succeeded(t *testing.T, run string, tokens int64) {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		SELECT account_id, workflow_id, 1, host, 'Done', 'in', 'succeeded', now(), now(), 'container' FROM workflow_runs WHERE id = $1
		RETURNING id::text`, run).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, input_tokens, output_tokens, started_at)
		VALUES (1, $1, 'host-a', 'claude', 200, $2, $2, now())`, id, tokens/2); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayTokenCaps(t *testing.T) {
	t.Parallel()
	f := setup(t)
	claude := []string{"claude"}
	root, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	mint := func(spec GatewaySpec) (Gateway, error) {
		_, g, err := f.s.MintGateway(ctx, root.Reveal(), Binding{Host: "host-a", ContainerID: "c1"}, spec)
		return g, err
	}

	// Asked for: kept as asked.
	g, err := mint(GatewaySpec{Providers: claude, CapTokens: 1234})
	if err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != 1234 || g.CapSource != "requested" {
		t.Errorf("requested cap: %d %q", g.CapTokens, g.CapSource)
	}
	// No history: the store's configured default, else the package's.
	g, err = mint(GatewaySpec{Providers: claude})
	if err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != DefaultCapTokens || g.CapSource != "default" {
		t.Errorf("default cap: %d %q", g.CapTokens, g.CapSource)
	}
	f.s.DefaultCapTokens = 777
	g, err = mint(GatewaySpec{Providers: claude})
	if err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != 777 || g.CapSource != "default" {
		t.Errorf("configured default cap: %d %q", g.CapTokens, g.CapSource)
	}
	// Two succeeded runs are not yet a baseline; the third makes the median (2000) x 3.
	f.succeeded(t, f.run, 1000)
	f.succeeded(t, f.run, 2000)
	g, err = mint(GatewaySpec{Providers: claude})
	if err != nil {
		t.Fatal(err)
	}
	if g.CapSource != "default" {
		t.Errorf("two runs gave a %q cap", g.CapSource)
	}
	f.succeeded(t, f.run, 9000)
	g, err = mint(GatewaySpec{Providers: claude})
	if err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != 6000 || g.CapSource != "workflow_median" {
		t.Errorf("median cap: %d %q, want 6000 workflow_median", g.CapTokens, g.CapSource)
	}
	var stored int64
	var source string
	if err := f.d.Owner.QueryRow(ctx, `SELECT cap_tokens, cap_source FROM derived_credentials WHERE id = $1`, g.ID).Scan(&stored, &source); err != nil {
		t.Fatal(err)
	}
	if stored != 6000 || source != "workflow_median" {
		t.Errorf("stored cap %d %q", stored, source)
	}

	// Host-scoped: asked for, else the configured default; never a workflow's.
	_, h, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: claude})
	if err != nil {
		t.Fatal(err)
	}
	if h.CapTokens != 777 || h.CapSource != "default" {
		t.Errorf("host default cap: %d %q", h.CapTokens, h.CapSource)
	}
	_, h, err = f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: claude, CapTokens: 50})
	if err != nil {
		t.Fatal(err)
	}
	if h.CapTokens != 50 || h.CapSource != "requested" {
		t.Errorf("host requested cap: %d %q", h.CapTokens, h.CapSource)
	}
	if _, _, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: claude, CapTokens: -1}); !errors.Is(err, ErrBadRequest) {
		t.Errorf("negative cap: %v", err)
	}
}

// A workflow's median raises its runs' cap above the server's default and never lowers it.
func TestWorkflowMedianNeverLowersTheDefaultCap(t *testing.T) {
	t.Parallel()
	f := setup(t)
	root, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	check := func(name string, serverDefault, requested, wantCap int64, wantSource string) {
		t.Helper()
		f.s.DefaultCapTokens = serverDefault
		_, g, err := f.s.MintGateway(ctx, root.Reveal(), Binding{Host: "host-a", ContainerID: "c1"},
			GatewaySpec{Providers: []string{"claude"}, CapTokens: requested})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var stored int64
		var source string
		if err := f.d.Owner.QueryRow(ctx, `SELECT cap_tokens, cap_source FROM derived_credentials WHERE id = $1`, g.ID).Scan(&stored, &source); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if g.CapTokens != wantCap || g.CapSource != wantSource || stored != wantCap || source != wantSource {
			t.Errorf("%s: minted %d %q, stored %d %q, want %d %q", name, g.CapTokens, g.CapSource, stored, source, wantCap, wantSource)
		}
	}

	f.succeeded(t, f.run, 1000)
	f.succeeded(t, f.run, 2000)
	check("two succeeded runs", 100, 0, 100, CapDefault)

	// The third makes the median 2000, so the workflow's cap is 6000.
	f.succeeded(t, f.run, 9000)
	check("median above the default", 5999, 0, 6000, CapWorkflowMedian)
	check("median equal to the default", 6000, 0, 6000, CapDefault)
	check("median below the default", 6001, 0, 6001, CapDefault)
	check("median below the package's default", 0, 0, DefaultCapTokens, CapDefault)
	check("requested below both", 7000, 50, 50, CapRequested)

	// Raised by hand: the run's later tokens have the higher cap, and none a lower one than without it.
	raise := func(to int64) {
		t.Helper()
		if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET token_cap_tokens = $2 WHERE id = $1`, f.run, to); err != nil {
			t.Fatal(err)
		}
	}
	raise(8000)
	check("raised", 100, 0, 8000, CapRequested)
	check("raised above what is requested", 100, 50, 8000, CapRequested)
	raise(200)
	check("raised to less than the median", 100, 0, 6000, CapWorkflowMedian)

	// A host-scoped token has no workflow: the default, whatever the median.
	f.s.DefaultCapTokens = 100
	_, h, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if h.CapTokens != 100 || h.CapSource != CapDefault {
		t.Errorf("host-scoped: %d %q, want 100 default", h.CapTokens, h.CapSource)
	}
}

// RevokeRunGateway is the run page's kill switch: every live gateway token of the run ends, no
// new one is minted for it, and a hard revoke tells the gateway to cut streams in flight.
func TestRevokeRunGateway(t *testing.T) {
	t.Parallel()
	f := setup(t)
	listener, err := dbtest.Pool(t, f.d).Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := listener.Hijack()
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN run_credential_revoked"); err != nil {
		t.Fatal(err)
	}

	root, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	b := Binding{Host: "host-a", ContainerID: "c1"}
	_, g1, err := f.s.MintGateway(ctx, root.Reveal(), b, GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	_, g2, err := f.s.MintGateway(ctx, root.Reveal(), b, GatewaySpec{Providers: []string{"codex"}})
	if err != nil {
		t.Fatal(err)
	}
	// Another run's token, and a host-scoped one, are untouched.
	_, other, err := f.gatewayFor(t, f.anotherRun(t), "x1", GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	_, host, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.RevokeRunGateway(ctx, 2, f.run, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("another account's run: %v", err)
	}
	if _, err := f.s.RevokeRunGateway(ctx, 1, "not-a-uuid", false); !errors.Is(err, ErrNotFound) {
		t.Errorf("a malformed run id: %v", err)
	}
	n, err := f.s.RevokeRunGateway(ctx, 1, f.run, false)
	if err != nil || n != 2 {
		t.Fatalf("soft revoke: %d %v, want 2", n, err)
	}
	live := func(id string) bool {
		t.Helper()
		var ok bool
		if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at IS NULL FROM derived_credentials WHERE id = $1`, id).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if live(g1.ID) || live(g2.ID) || !live(other.ID) || !live(host.ID) {
		t.Errorf("after revoke: g1 %v g2 %v other %v host %v", live(g1.ID), live(g2.ID), live(other.ID), live(host.ID))
	}
	// The root itself lives on (the run is not killed), but it mints no new gateway token.
	if _, err := f.s.Authenticate(ctx, root.Reveal(), b); err != nil {
		t.Errorf("root after a gateway revoke: %v", err)
	}
	if _, _, err := f.s.MintGateway(ctx, root.Reveal(), b, GatewaySpec{Providers: []string{"claude"}}); !errors.Is(err, ErrGatewayRevoked) {
		t.Errorf("mint after revoke: %v", err)
	}

	// A soft revoke sends only the dc: notifications; a hard one (even of tokens already revoked)
	// sends cut:<id> for each of the run's gateway tokens.
	waitFor(t, conn, "dc:"+g1.ID, "dc:"+g2.ID)
	n, err = f.s.RevokeRunGateway(ctx, 1, f.run, true)
	if err != nil || n != 0 {
		t.Fatalf("hard revoke: %d %v, want 0 newly revoked", n, err)
	}
	waitFor(t, conn, "cut:"+g1.ID, "cut:"+g2.ID)

	var rows, hard int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE hard) FROM gateway_revocations WHERE run_id = $1`, f.run).
		Scan(&rows, &hard); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || hard != 1 {
		t.Errorf("gateway_revocations: %d rows, %d hard", rows, hard)
	}
	var events int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit WHERE run_id = $1 AND action = 'secret.revoke'`, f.run).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 2 {
		t.Errorf("%d revoke audit events, want 2", events)
	}
}

// anotherRun is another container run of account 1 on host-a.
func (f fixture) anotherRun(t *testing.T) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		SELECT account_id, workflow_id, 1, host, 'Other', 'in', 'running', now(), now(), 'container' FROM workflow_runs WHERE id = $1
		RETURNING id::text`, f.run).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// waitFor waits for each payload on the run_credential_revoked listener, in any order.
func waitFor(t *testing.T, conn *pgx.Conn, payloads ...string) {
	t.Helper()
	want := map[string]bool{}
	for _, p := range payloads {
		want[p] = false
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for seen := 0; seen < len(want); {
		n, err := conn.WaitForNotification(wctx)
		if err != nil {
			t.Fatalf("notifications seen %v: %v", want, err)
		}
		if got, ok := want[n.Payload]; ok && !got {
			want[n.Payload] = true
			seen++
		}
	}
}
