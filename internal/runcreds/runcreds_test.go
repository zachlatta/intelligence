package runcreds

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

var ctx = context.Background()

// clock is a settable time for expiry tests.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	d       dbtest.DB
	s       *Store
	clk     *clock
	run     string // account 1's container run on host-a
	v1Run   string // account 1's paseo run on host-a
	session string // account 1's container Grimm session on host-a
	other   string // account 2's container run on host-a
}

func setup(t *testing.T) fixture {
	t.Helper()
	d := dbtest.New(t)
	f := fixture{d: d, clk: &clock{t: time.Now().UTC()}}
	f.s = &Store{DB: d.Owner, Now: f.clk.now}
	exec := func(q string, dst *string, args ...any) {
		t.Helper()
		var err error
		if dst == nil {
			_, err = d.Owner.Exec(ctx, q, args...)
		} else {
			err = d.Owner.QueryRow(ctx, q, args...).Scan(dst)
		}
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, id := range []int64{1, 2} {
		exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES ($1::bigint, 'user' || $1::text, 'x', 'role_' || $1::text)`, nil, id)
	}
	run := func(account int64, runtime string) string {
		var wf, id string
		exec(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, &wf, account)
		exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, nil, wf, account)
		exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), $3) RETURNING id::text`, &id, account, wf, runtime)
		return id
	}
	f.run = run(1, "container")
	f.v1Run = run(1, "paseo")
	f.other = run(2, "container")
	exec(`INSERT INTO grimm_sessions (account_id, host, repo, branch, runtime) VALUES (1, 'host-a', '/srv/repo', 'grimm-1', 'container') RETURNING id::text`, &f.session)
	return f
}

func (f fixture) mint(t *testing.T, owner Owner, container string, gen int) (Secret, Credential) {
	t.Helper()
	tok, c, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: owner, ContainerID: container, Generation: gen, Scopes: []string{"workflow", "secret"}})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return tok, c
}

func (f fixture) reason(t *testing.T, id string) string {
	t.Helper()
	var r string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_reason FROM run_credentials WHERE id = $1`, id).Scan(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestMintStoresOnlyTheHash(t *testing.T) {
	t.Parallel()
	f := setup(t)
	tok, c := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	raw := tok.Reveal()
	if !strings.HasPrefix(raw, RunPrefix) || len(raw) != len(RunPrefix)+43 {
		t.Fatalf("token shape: prefix %q, length %d", raw[:4], len(raw))
	}
	var hash []byte
	if err := f.d.Owner.QueryRow(ctx, `SELECT token_hash FROM run_credentials WHERE id = $1`, c.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256([]byte(raw)); !bytes.Equal(hash, sum[:]) {
		t.Fatal("token_hash is not the token's SHA-256")
	}
	if c.HardExpiresAt.Sub(c.CreatedAt) != MaxHardTTL || c.IdleTimeout != DefaultIdleTimeout {
		t.Fatalf("expiry %v idle %v", c.HardExpiresAt.Sub(c.CreatedAt), c.IdleTimeout)
	}
	gw, _, err := f.s.MintGateway(ctx, raw, Binding{Host: "host-a", ContainerID: "c1"}, GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	// No row anywhere holds either token, nor its base64 body.
	for _, tbl := range []string{"run_credentials", "derived_credentials", "secret_events"} {
		for _, s := range []string{raw, gw.Reveal(), raw[4:], gw.Reveal()[4:]} {
			var n int
			if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` x WHERE strpos(to_jsonb(x)::text, $1) > 0`, s).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatalf("%s holds a token", tbl)
			}
		}
	}
	var events int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_events WHERE kind = 'mint' AND run_id = $1`, f.run).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 2 {
		t.Fatalf("%d mint events, want 2 (root and gateway)", events)
	}
}

func TestTamperedTokensAreRefused(t *testing.T) {
	t.Parallel()
	f := setup(t)
	tok, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	raw := tok.Reveal()
	b := Binding{Host: "host-a", ContainerID: "c1"}
	if _, err := f.s.Authenticate(ctx, raw, b); err != nil {
		t.Fatalf("genuine token: %v", err)
	}
	flip := func(i int) string {
		c := raw[i]
		r := byte('A')
		if c == 'A' {
			r = 'B'
		}
		return raw[:i] + string(r) + raw[i+1:]
	}
	for name, bad := range map[string]string{
		"last character":  flip(len(raw) - 1),
		"first character": flip(4),
		"truncated":       raw[:len(raw)-1],
		"extended":        raw + "A",
		"gateway prefix":  GatewayPrefix + raw[4:],
		"no prefix":       raw[4:],
		"padded":          raw + "=",
		"empty":           "",
		"whitespace":      " " + raw,
	} {
		if _, err := f.s.Authenticate(ctx, bad, b); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v, want ErrInvalid", name, err)
		}
	}
}

func TestWrongHostContainerOrRunIsRefused(t *testing.T) {
	t.Parallel()
	f := setup(t)
	tok, _ := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	raw := tok.Reveal()
	for _, tc := range []struct {
		name string
		b    Binding
		want error
	}{
		{"other host", Binding{Host: "host-b", ContainerID: "c1"}, ErrWrongHost},
		{"no host", Binding{ContainerID: "c1"}, ErrWrongHost},
		{"other container", Binding{Host: "host-a", ContainerID: "c2"}, ErrWrongContainer},
		{"other run", Binding{Host: "host-a", ContainerID: "c1", Owner: Owner{RunID: f.v1Run}}, ErrWrongRun},
		{"a session", Binding{Host: "host-a", ContainerID: "c1", Owner: Owner{SessionID: f.session}}, ErrWrongRun},
		{"its run", Binding{Host: "host-a", ContainerID: "c1", Owner: Owner{RunID: f.run}}, nil},
	} {
		if _, err := f.s.Authenticate(ctx, raw, tc.b); !errors.Is(err, tc.want) {
			t.Errorf("%s: err %v, want %v", tc.name, err, tc.want)
		}
	}
	// A gateway token cannot be minted from the wrong host either.
	if _, _, err := f.s.MintGateway(ctx, raw, Binding{Host: "host-b", ContainerID: "c1"}, GatewaySpec{Providers: []string{"claude"}}); !errors.Is(err, ErrWrongHost) {
		t.Errorf("gateway from another host: %v", err)
	}
}

func TestMintRefusals(t *testing.T) {
	t.Parallel()
	f := setup(t)
	req := func(mod func(*MintRequest)) error {
		r := MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{RunID: f.run}, ContainerID: "c1"}
		mod(&r)
		_, _, err := f.s.Mint(ctx, r)
		return err
	}
	for _, tc := range []struct {
		name string
		mod  func(*MintRequest)
		want error
	}{
		{"not placed on the host", func(r *MintRequest) { r.Host = "host-b" }, ErrNotPlaced},
		{"another account's run", func(r *MintRequest) { r.Owner.RunID = f.other }, ErrNotFound},
		{"unknown run", func(r *MintRequest) { r.Owner.RunID = "00000000-0000-0000-0000-000000000000" }, ErrNotFound},
		{"malformed run id", func(r *MintRequest) { r.Owner.RunID = "not-a-uuid" }, ErrNotFound},
		{"V1 paseo run", func(r *MintRequest) { r.Owner.RunID = f.v1Run }, ErrNotContainer},
		{"run and session", func(r *MintRequest) { r.Owner.SessionID = f.session }, ErrBadRequest},
		{"no container", func(r *MintRequest) { r.ContainerID = "" }, ErrBadRequest},
		{"negative generation", func(r *MintRequest) { r.Generation = -1 }, ErrBadRequest},
		{"odd scope", func(r *MintRequest) { r.Scopes = []string{"a b"} }, ErrBadRequest},
	} {
		if err := req(tc.mod); !errors.Is(err, tc.want) {
			t.Errorf("%s: err %v, want %v", tc.name, err, tc.want)
		}
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, f.run); err != nil {
		t.Fatal(err)
	}
	if err := req(func(*MintRequest) {}); !errors.Is(err, ErrEnded) {
		t.Errorf("ended run: %v", err)
	}
}

func TestGenerations(t *testing.T) {
	t.Parallel()
	f := setup(t)
	owner := Owner{RunID: f.run}
	old, c0 := f.mint(t, owner, "c1", 1)
	// Another container at the same generation, or an older generation, is refused.
	for _, r := range []MintRequest{
		{AccountID: 1, Host: "host-a", Owner: owner, ContainerID: "c2", Generation: 1},
		{AccountID: 1, Host: "host-a", Owner: owner, ContainerID: "c1", Generation: 0},
	} {
		if _, _, err := f.s.Mint(ctx, r); !errors.Is(err, ErrStaleGeneration) {
			t.Errorf("gen %d %s: %v", r.Generation, r.ContainerID, err)
		}
	}
	// The same container renews: the old token is revoked (ttl).
	renewed, c1 := f.mint(t, owner, "c1", 1)
	if _, err := f.s.Authenticate(ctx, old.Reveal(), Binding{Host: "host-a", ContainerID: "c1"}); !errors.Is(err, ErrRevoked) {
		t.Errorf("renewed-away token: %v", err)
	}
	if got := f.reason(t, c0.ID); got != "ttl" {
		t.Errorf("renewal reason %q", got)
	}
	// A newer generation replaces it (generation).
	_, c2 := f.mint(t, owner, "c2", 2)
	if _, err := f.s.Authenticate(ctx, renewed.Reveal(), Binding{Host: "host-a", ContainerID: "c1"}); !errors.Is(err, ErrRevoked) {
		t.Errorf("old generation's token: %v", err)
	}
	if got := f.reason(t, c1.ID); got != "generation" {
		t.Errorf("replacement reason %q", got)
	}
	_ = c2
	// One live credential per run, whatever happens.
	var live int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, f.run).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 1 {
		t.Fatalf("%d live credentials", live)
	}
}

func TestContainerExitNeedsANewGeneration(t *testing.T) {
	t.Parallel()
	f := setup(t)
	owner := Owner{RunID: f.run}
	tok, c := f.mint(t, owner, "c1", 0)
	b := Binding{Host: "host-a", ContainerID: "c1"}
	if err := f.s.Revoke(ctx, tok.Reveal(), b, "idle"); !errors.Is(err, ErrBadRequest) {
		t.Errorf("host-chosen idle reason: %v", err)
	}
	if err := f.s.Revoke(ctx, tok.Reveal(), b, "container_exit"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Revoke(ctx, tok.Reveal(), b, "container_exit"); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if got := f.reason(t, c.ID); got != "container_exit" {
		t.Errorf("reason %q", got)
	}
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: owner, ContainerID: "c1"}); !errors.Is(err, ErrKilled) {
		t.Errorf("re-mint after exit: %v", err)
	}
	f.mint(t, owner, "c1b", 1)
}

func TestIdleAndHardExpiry(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := Binding{Host: "host-a", ContainerID: "c1"}
	tok, c := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	// Heartbeats keep it alive past its idle timeout.
	for range 3 {
		f.clk.add(DefaultIdleTimeout - time.Minute)
		if _, err := f.s.Heartbeat(ctx, tok.Reveal(), b); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
	}
	// Without one, it expires and is revoked (idle).
	f.clk.add(DefaultIdleTimeout)
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrExpired) {
		t.Fatalf("idle: %v", err)
	}
	if got := f.reason(t, c.ID); got != "idle" {
		t.Errorf("reason %q", got)
	}
	// An idle-expired container may re-mint (a sleeping laptop wakes).
	tok, c = f.mint(t, Owner{RunID: f.run}, "c1", 0)
	// The hard expiry ends it even with heartbeats.
	for i := 0; i < 60; i++ {
		f.clk.add(25 * time.Minute)
		if _, err := f.s.Heartbeat(ctx, tok.Reveal(), b); err != nil {
			if !errors.Is(err, ErrExpired) {
				t.Fatal(err)
			}
			break
		}
	}
	if got := f.reason(t, c.ID); got != "ttl" {
		t.Errorf("reason %q, want ttl", got)
	}
	// A short TTL is honoured, and the idle timeout never outlives it.
	_, c, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{RunID: f.run}, ContainerID: "c1", HardTTL: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if c.HardExpiresAt.Sub(c.CreatedAt) != 10*time.Minute || c.IdleTimeout != 10*time.Minute {
		t.Errorf("ttl %v idle %v", c.HardExpiresAt.Sub(c.CreatedAt), c.IdleTimeout)
	}
	f.clk.add(11 * time.Minute)
	if n, err := f.s.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("sweep revoked %d: %v", n, err)
	}
}

func TestRunEndCascades(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := Binding{Host: "host-a", ContainerID: "c1"}
	tok, c := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	_, gw, err := f.s.MintGateway(ctx, tok.Reveal(), b, GatewaySpec{Providers: []string{"codex", "claude", "claude"}, Routes: []string{"pdw"}, BudgetUSD: ptr(5.5)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(gw.Providers, ",") != "claude,codex" || gw.Host != "host-a" || !gw.ExpiresAt.Equal(c.HardExpiresAt) {
		t.Fatalf("gateway %+v", gw)
	}
	// Another kind derived from the same root waits for the broker's upstream revocation.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO derived_credentials (account_id, run_credential_id, kind, upstream_ref, delivery)
		VALUES (1, $1, 'pdw_token', 'tok1', 'proxy')`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, f.run); err != nil {
		t.Fatal(err)
	}
	if got := f.reason(t, c.ID); got != "run_ended" {
		t.Errorf("root reason %q", got)
	}
	rows, err := f.d.Owner.Query(ctx, `SELECT kind, revoked_at IS NOT NULL, revoke_result FROM derived_credentials WHERE run_credential_id = $1 ORDER BY kind`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var kind, result string
		var revoked bool
		if err := rows.Scan(&kind, &revoked, &result); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s:%v:%s", kind, revoked, result))
	}
	if strings.Join(got, " ") != "gateway:true:ok pdw_token:true:" {
		t.Errorf("derived after run end: %v", got)
	}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrRevoked) {
		t.Errorf("after run end: %v", err)
	}
}

func TestSessionCredentials(t *testing.T) {
	t.Parallel()
	f := setup(t)
	owner := Owner{SessionID: f.session}
	tok, c := f.mint(t, owner, "s1", 0)
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "s1", Owner: owner}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "s1", Owner: Owner{RunID: f.run}}); !errors.Is(err, ErrWrongRun) {
		t.Errorf("as a run: %v", err)
	}
	// A run and a session each hold their own live credential.
	f.mint(t, Owner{RunID: f.run}, "c1", 0)
	if _, err := f.d.Owner.Exec(ctx, `UPDATE grimm_sessions SET status = 'archived', archived_at = now() WHERE id = $1`, f.session); err != nil {
		t.Fatal(err)
	}
	if got := f.reason(t, c.ID); got != "session_ended" {
		t.Errorf("reason %q", got)
	}
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: owner, ContainerID: "s1", Generation: 1}); !errors.Is(err, ErrEnded) {
		t.Errorf("archived session: %v", err)
	}
}

func TestHostScopedGateway(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, g, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"claude"}, BudgetUSD: ptr(20.0)})
	if err != nil {
		t.Fatal(err)
	}
	if g.RunCredentialID != "" || g.ExpiresAt.Sub(f.clk.now().Truncate(time.Microsecond)) != DefaultHostTTL {
		t.Fatalf("host gateway %+v", g)
	}
	for _, spec := range []GatewaySpec{{}, {Providers: []string{""}}, {Providers: []string{"x"}, BudgetUSD: ptr(-1.0)}} {
		if _, _, err := f.s.MintHostGateway(ctx, 1, "host-a", spec); !errors.Is(err, ErrBadRequest) {
			t.Errorf("spec %+v: %v", spec, err)
		}
	}
	if _, _, err := f.s.MintHostGateway(ctx, 1, "", GatewaySpec{Providers: []string{"x"}}); !errors.Is(err, ErrBadRequest) {
		t.Errorf("no host: %v", err)
	}
	f.clk.add(DefaultHostTTL)
	if _, err := f.s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var result string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1`, g.ID).Scan(&result); err != nil {
		t.Fatal(err)
	}
	if result != "already_expired" {
		t.Errorf("swept result %q", result)
	}
	if err := f.s.RevokeGateway(ctx, 1, g.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoking a revoked token: %v", err)
	}
}

// A host revokes only its own gateway tokens: another host's, another account's or a malformed id
// is not found, and a revoked token cannot be revoked again.
func TestRevokeHostGatewayIsHostScoped(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, g, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		account int64
		host    string
		id      string
	}{{1, "host-b", g.ID}, {2, "host-a", g.ID}, {1, "host-a", "nope"}, {1, "", g.ID}} {
		if err := f.s.RevokeHostGateway(ctx, c.account, c.host, c.id); !errors.Is(err, ErrNotFound) {
			t.Errorf("account %d host %q id %q: %v", c.account, c.host, c.id, err)
		}
	}
	if err := f.s.RevokeHostGateway(ctx, 1, "host-a", g.ID); err != nil {
		t.Fatal(err)
	}
	var result string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1 AND revoked_at IS NOT NULL`, g.ID).Scan(&result); err != nil || result != "ok" {
		t.Fatalf("revoked %q (%v)", result, err)
	}
	if err := f.s.RevokeHostGateway(ctx, 1, "host-a", g.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("again: %v", err)
	}
}

func TestManualRevokeIsAccountScoped(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, c := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	if err := f.s.RevokeByID(ctx, 2, c.ID, "manual"); !errors.Is(err, ErrNotFound) {
		t.Errorf("other account: %v", err)
	}
	if err := f.s.RevokeByID(ctx, 1, c.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RevokeByID(ctx, 1, c.ID, "manual"); err != nil {
		t.Errorf("again: %v", err)
	}
	if got := f.reason(t, c.ID); got != "manual" {
		t.Errorf("reason %q", got)
	}
}

// No token reaches a log, a printed value, a JSON encoding or an error, on any path.
func TestNoTokenInLogs(t *testing.T) {
	t.Parallel()
	f := setup(t)
	tok, c := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	gw, _, err := f.s.MintGateway(ctx, tok.Reveal(), Binding{Host: "host-a", ContainerID: "c1"}, GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	log.Info("minted", "token", tok, "gateway", gw, "credential", c)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("minted", "token", tok)
	fmt.Fprintf(&buf, "%v %s %+v %q\n", tok, gw, struct{ T Secret }{tok}, tok)
	js, _ := json.Marshal(map[string]any{"token": tok, "gateway": gw})
	buf.Write(js)
	for _, bad := range []string{tok.Reveal(), gw.Reveal()} {
		for _, b := range []Binding{{Host: "host-b", ContainerID: "c1"}, {Host: "host-a", ContainerID: "c2"}, {}} {
			if _, err := f.s.Authenticate(ctx, bad, b); err != nil {
				buf.WriteString(err.Error())
			}
		}
		for _, n := range []string{bad, bad + " x"} {
			if _, _, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{n}}); err != nil {
				buf.WriteString(err.Error())
			}
		}
	}
	for _, s := range []string{tok.Reveal(), gw.Reveal(), tok.Reveal()[4:], gw.Reveal()[4:]} {
		if strings.Contains(buf.String(), s) {
			t.Fatal("a token reached the log output")
		}
	}
	if !strings.Contains(buf.String(), "irt_…") || !strings.Contains(buf.String(), "igt_…") {
		t.Fatal("redacted tokens missing: the test did not log them")
	}
}

func ptr[T any](v T) *T { return &v }

// Run revokes idle and hard-expired roots on its own, with nobody presenting them: the revocation
// cascades to their gateway tokens and notifies run_credential_revoked for each.
func TestRunSweepsExpiredRootsUnused(t *testing.T) {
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
	idleTok, idle := f.mint(t, Owner{RunID: f.run}, "c1", 0)
	_, gw, err := f.s.MintGateway(ctx, idleTok.Reveal(), Binding{Host: "host-a", ContainerID: "c1"}, GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	sessTok, hard, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{SessionID: f.session},
		ContainerID: "s1", HardTTL: 40 * time.Minute, IdleTimeout: 40 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	// The session's root is heartbeated (never idle) but passes its hard expiry; the run's root
	// gets no heartbeat and idles out.
	f.clk.add(25 * time.Minute)
	if _, err := f.s.Heartbeat(ctx, sessTok.Reveal(), Binding{Host: "host-a", ContainerID: "s1"}); err != nil {
		t.Fatal(err)
	}
	f.clk.add(20 * time.Minute)

	var logged []string
	var mu sync.Mutex
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.Run(c, 20*time.Millisecond, func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, fmt.Sprintf(format, args...))
		})
	}()
	t.Cleanup(func() { cancel(); <-done })

	want := map[string]bool{"rc:" + idle.ID: false, "rc:" + hard.ID: false, "dc:" + gw.ID: false}
	wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
	defer wcancel()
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
	if got := f.reason(t, idle.ID); got != "idle" {
		t.Errorf("idle root reason %q", got)
	}
	if got := f.reason(t, hard.ID); got != "ttl" {
		t.Errorf("hard-expired root reason %q", got)
	}
	var result string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1 AND revoked_at IS NOT NULL`, gw.ID).Scan(&result); err != nil || result != "ok" {
		t.Errorf("gateway token after sweep: %q %v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 0 {
		t.Errorf("sweep logged %v", logged)
	}
}
