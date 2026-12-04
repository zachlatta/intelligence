package grimm

import (
	"errors"
	"strings"
	"testing"
)

// A session's runtime is optional: "" and "paseo" run on V1 (the host's Paseo daemon) and are
// recorded as paseo; "container" is refused until V2 is enabled; anything else is not a runtime.
func TestSessionRuntimeAcceptsOnlyPaseoForNow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for _, rt := range []string{"", "paseo", " Paseo "} {
		id, err := r.s.CreateSession(t.Context(), r.acct, NewSession{Host: "host-1", Repo: "/w/app", Runtime: rt})
		if err != nil {
			t.Fatalf("runtime %q: %v", rt, err)
		}
		if got := r.one(`SELECT runtime FROM grimm_sessions WHERE id = $1`, id); got != "paseo" {
			t.Fatalf("runtime %q recorded as %v", rt, got)
		}
	}
	for rt, want := range map[string]string{"container": "container runtime not enabled yet", "docker": `runtime "docker"`} {
		_, err := r.s.CreateSession(t.Context(), r.acct, NewSession{Host: "host-1", Repo: "/w/app", Runtime: rt})
		var bad *Error
		if err == nil || !errors.As(err, &bad) || bad.Status != 400 || !strings.Contains(err.Error(), want) {
			t.Fatalf("runtime %q: %v, want a bad request saying %q", rt, err, want)
		}
	}
	if got := r.one(`SELECT count(*) FROM grimm_sessions WHERE runtime <> 'paseo'`); got != int64(0) {
		t.Fatalf("%v non-paseo sessions", got)
	}
}

// The supervisor drives only paseo sessions: a forged container session is not reconciled (its
// finished worktree command starts no Paseo manager) and its host is not watched for it.
func TestSupervisorIgnoresContainerSessions(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Post(ctx, r.acct, id, "Build the CSV tool"); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE grimm_sessions SET runtime = 'container' WHERE id = $1`, id)
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	hosts, err := r.s.Pass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 0 {
		t.Fatalf("supervisor watched hosts %v for a container session", hosts)
	}
	r.reconcile(id)
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("supervisor sent Paseo commands for a container session: %+v", cs)
	}
	if got := r.one(`SELECT workspace_id FROM grimm_sessions WHERE id = $1`, id); got != "" {
		t.Fatalf("supervisor reconciled a container session's worktree: %v", got)
	}

	// The control: the same session back on paseo goes on to start its manager.
	r.exec(`UPDATE grimm_sessions SET runtime = 'paseo' WHERE id = $1`, id)
	if hosts, err := r.s.Pass(ctx); err != nil || len(hosts) != 1 {
		t.Fatalf("control: hosts %v, %v", hosts, err)
	}
	r.take("create_agent")
}

// Sandboxes being removed are tracked only for paseo sessions.
func TestSandboxRemovalIgnoresContainerSessions(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id, err := r.s.CreateSession(t.Context(), r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.exec(`INSERT INTO commands (id, host, kind, args, status, created_at, expires_at, finished_at)
		VALUES (gen_random_uuid(), 'host-1', 'sandbox_remove', '{}', 'succeeded', now(), now() + interval '1 hour', now())`)
	r.exec(`UPDATE grimm_sessions SET status = 'archived', archived_at = now(), container = true, container_status = 'removing', runtime = 'container',
		container_remove_command_id = (SELECT id FROM commands WHERE kind = 'sandbox_remove') WHERE id = $1`, id)
	if _, err := r.s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT container_status FROM grimm_sessions WHERE id = $1`, id); got != "removing" {
		t.Fatalf("container session's sandbox moved to %v", got)
	}
	r.exec(`UPDATE grimm_sessions SET runtime = 'paseo' WHERE id = $1`, id)
	if _, err := r.s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT container_status FROM grimm_sessions WHERE id = $1`, id); got != "removed" {
		t.Fatalf("control: paseo session's sandbox is %v", got)
	}
}
