package runcreds

import (
	"errors"
	"testing"
	"time"
)

func (f fixture) shell(t *testing.T, account int64, host string) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO shell_sessions (account_id, host, repo_url, image)
		VALUES ($1, $2, 'github.com/acme/app', 'example.com/runtime@sha256:x') RETURNING id::text`, account, host).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A shell session's credential is its own: bound to its host and container, renewed while the session
// is open, for the shell's few routes alone, and gone with the session.
func TestMintForAShell(t *testing.T) {
	t.Parallel()
	f := setup(t)
	shell, other := f.shell(t, 1, "host-a"), f.shell(t, 1, "host-a")
	own := Owner{ShellID: shell}
	tok, _ := f.mint(t, own, "ir-s-g0", 0)
	second, _ := f.mint(t, Owner{ShellID: other}, "ir-o-g0", 0) // two at once on one host
	b := Binding{Host: "host-a", ContainerID: "ir-s-g0", Owner: own}
	if got, err := f.s.Authenticate(ctx, tok.Reveal(), b); err != nil || got.Owner != own || got.AccountID != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	b.Owner = Owner{ShellID: other}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrWrongRun) {
		t.Errorf("as another shell: %v", err)
	}
	b.Owner = own
	for _, route := range []string{"land", "ssh", "egress"} {
		if _, _, err := f.s.MintGateway(ctx, tok.Reveal(), b, GatewaySpec{Providers: []string{"claude"}, Routes: []string{"git", route}}); !errors.Is(err, ErrBadRequest) {
			t.Errorf("a gateway token for %s: %v", route, err)
		}
	}
	spec := GatewaySpec{Providers: []string{"claude", "codex"}, Routes: []string{"git", "pdw", "secrets"}}
	if _, _, err := f.s.MintGateway(ctx, tok.Reveal(), b, spec); err != nil {
		t.Fatal(err)
	}

	// A host that slept past the idle timeout gets a new one for the same container.
	f.clk.add(DefaultIdleTimeout + time.Minute)
	if _, err := f.s.Heartbeat(ctx, tok.Reveal(), b); !errors.Is(err, ErrExpired) {
		t.Fatalf("after its idle timeout: %v", err)
	}
	tok, _ = f.mint(t, own, "ir-s-g0", 0)
	_, g, err := f.s.MintGateway(ctx, tok.Reveal(), b, spec)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.d.Owner.Exec(ctx, `UPDATE shell_sessions SET ended_at = now(), end_reason = 'exit' WHERE id = $1`, shell); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Authenticate(ctx, tok.Reveal(), b); !errors.Is(err, ErrRevoked) {
		t.Errorf("after its session: %v", err)
	}
	var live int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE id = $1 AND revoked_at IS NULL`, g.ID).Scan(&live); err != nil || live != 0 {
		t.Errorf("its gateway token lives: %d %v", live, err)
	}
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: own, ContainerID: "ir-s-g0"}); !errors.Is(err, ErrEnded) {
		t.Errorf("minted after its session: %v", err)
	}
	if _, err := f.s.Authenticate(ctx, second.Reveal(), Binding{Host: "host-a", ContainerID: "ir-o-g0"}); errors.Is(err, ErrRevoked) {
		t.Error("the other shell's credential went with it")
	}
}

func TestMintRefusesShellsItShouldNot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	for name, tc := range map[string]struct {
		id   string
		want error
	}{
		"elsewhere":       {f.shell(t, 1, "host-b"), ErrNotPlaced},
		"another account": {f.shell(t, 2, "host-a"), ErrNotFound},
		"a run's id":      {f.run, ErrNotFound},
		"no id":           {"nope", ErrNotFound},
	} {
		if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{ShellID: tc.id}, ContainerID: "ir-s-g0"}); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if _, _, err := f.s.Mint(ctx, MintRequest{AccountID: 1, Host: "host-a", Owner: Owner{ShellID: f.shell(t, 1, "host-a"), RunID: f.run}, ContainerID: "x"}); !errors.Is(err, ErrBadRequest) {
		t.Errorf("two owners: %v", err)
	}
}

// A shell whose host went away for good ends by itself, and what was approved for it with it; one whose
// host only slept goes on.
func TestSweepEndsLostShells(t *testing.T) {
	t.Parallel()
	f := setup(t)
	lost, never, kept := f.shell(t, 1, "host-a"), f.shell(t, 1, "host-a"), f.shell(t, 1, "host-a")
	f.mint(t, Owner{ShellID: lost}, "ir-l-g0", 0)
	f.mint(t, Owner{ShellID: kept}, "ir-k-g0", 0)
	f.clk.add(ShellLostAfter - time.Hour)
	f.mint(t, Owner{ShellID: kept}, "ir-k-g0", 0) // after a long sleep
	if _, err := f.s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	ended := func(id string) (reason string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT end_reason FROM shell_sessions WHERE id = $1`, id).Scan(&reason); err != nil {
			t.Fatal(err)
		}
		return reason
	}
	if ended(lost)+ended(never)+ended(kept) != "" {
		t.Error("ended within a day")
	}
	f.clk.add(2 * time.Hour)
	if _, err := f.s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if ended(lost) != "lost" || ended(never) != "lost" || ended(kept) != "" {
		t.Errorf("after a day: %q %q %q", ended(lost), ended(never), ended(kept))
	}
	var trail int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'shell.end' AND actor_kind = 'server'`).Scan(&trail); err != nil || trail != 2 {
		t.Errorf("%d audit events (%v)", trail, err)
	}
}
