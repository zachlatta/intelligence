package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSandboxSessionLifecycle(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	// Host without Docker sandbox capability rejects sandboxed session creation with 409.
	_, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:    "host-1",
		Repo:    "/w/app",
		Sandbox: true,
	})
	var ge *Error
	if !errors.As(err, &ge) || ge.Status != 409 {
		t.Fatalf("CreateSession on non-docker host = %v, want 409", err)
	}

	// Enable Docker sandbox capability on host-1 with claude wrapped.
	r.exec(`UPDATE hosts SET container_available = true, container_runtime = 'docker', container_default_image = 'intelligence-sandbox:latest', container_providers = ARRAY['claude'] WHERE name = 'host-1'`)

	// Invalid image is rejected with 400.
	_, err = r.s.CreateSession(ctx, r.acct, NewSession{
		Host:         "host-1",
		Repo:         "/w/app",
		Sandbox:      true,
		SandboxImage: "bad image;rm -rf /",
	})
	if !errors.As(err, &ge) || ge.Status != 400 {
		t.Fatalf("CreateSession with bad image = %v, want 400", err)
	}

	// Create sandboxed session.
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:    "host-1",
		Repo:    "/w/app",
		Title:   "Sandboxed test",
		Sandbox: true,
	})
	if err != nil {
		t.Fatalf("CreateSession sandbox: %v", err)
	}

	var isContainer bool
	var cStatus string
	if err := r.d.Owner.QueryRow(ctx, `SELECT container, container_status FROM grimm_sessions WHERE id = $1`, id).Scan(&isContainer, &cStatus); err != nil {
		t.Fatal(err)
	}
	if !isContainer || cStatus != "pending" {
		t.Fatalf("initial sandbox state = (%v, %q), want (true, pending)", isContainer, cStatus)
	}

	// Complete create_workspace; reconcile should enqueue sandbox_create and NOT start the manager yet.
	wsCmd := r.take(hostclient.CreateWorkspaceKind)
	r.succeed(wsCmd, mustJSON(t, hostclient.CommandResult{WorkspaceID: "ws-sbx"}))
	r.reconcile(id)

	sbxCmd := r.take(hostclient.SandboxCreateKind)
	if sbxCmd.Args["sessionId"] != id || sbxCmd.Args["workspaceId"] != "ws-sbx" {
		t.Fatalf("sandbox_create args = %+v", sbxCmd.Args)
	}
	var mgrCount int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_managers WHERE session_id = $1`, id).Scan(&mgrCount); err != nil {
		t.Fatal(err)
	}
	if mgrCount != 0 {
		t.Fatalf("manager should not start before sandbox is running, got %d managers", mgrCount)
	}

	// Complete sandbox_create; reconcile should mark container running and pre-start the manager.
	r.succeed(sbxCmd, mustJSON(t, hostclient.CommandResult{
		SandboxID:    "intelligence-sbx-1234",
		ContainerID:  "cid-abcdef123456",
		SandboxImage: "intelligence-sandbox:latest",
	}))
	r.reconcile(id)

	var cID, cImg string
	if err := r.d.Owner.QueryRow(ctx, `SELECT container_status, container_id, container_image FROM grimm_sessions WHERE id = $1`, id).Scan(&cStatus, &cID, &cImg); err != nil {
		t.Fatal(err)
	}
	if cStatus != "running" || cID != "cid-abcdef123456" || cImg != "intelligence-sandbox:latest" {
		t.Fatalf("after sandbox_create: status=%q id=%q img=%q", cStatus, cID, cImg)
	}

	// Manager create_agent is now enqueued with sandbox context in its prompt.
	mgrCmd := r.take(hostclient.CreateAgentKind)
	prompt, _ := mgrCmd.Args["prompt"].(string)
	if !strings.Contains(prompt, "Docker sandbox container") {
		t.Fatalf("manager prompt should mention Docker sandbox container:\n%s", prompt)
	}
	r.succeed(mgrCmd, mustJSON(t, hostclient.CommandResult{AgentID: "mgr-sbx"}))
	r.reconcile(id)

	// Archive session -> enqueues sandbox_remove and sets container_status = 'removing'.
	if err := r.s.ArchiveSession(ctx, r.acct, id, false); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	rmCmd := r.take(hostclient.SandboxRemoveKind)
	if rmCmd.Args["sessionId"] != id || rmCmd.Args["containerId"] != "cid-abcdef123456" {
		t.Fatalf("sandbox_remove args = %+v", rmCmd.Args)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT container_status FROM grimm_sessions WHERE id = $1`, id).Scan(&cStatus); err != nil {
		t.Fatal(err)
	}
	if cStatus != "removing" {
		t.Fatalf("container_status after archive = %q, want removing", cStatus)
	}

	// Supervisor Pass reconciles removing sandboxes even for archived sessions; one failing part
	// way, at any statement, reports it and leaves the sandbox removing for the next.
	r.succeed(rmCmd, mustJSON(t, hostclient.CommandResult{SandboxID: "intelligence-sbx-1234"}))
	if err := failEachStatement(t, r, func(ctx context.Context, s *Service) error {
		_, err := s.Pass(ctx)
		return err
	}); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT container_status FROM grimm_sessions WHERE id = $1`, id).Scan(&cStatus); err != nil {
		t.Fatal(err)
	}
	if cStatus != "removed" {
		t.Fatalf("container_status after sandbox_remove = %q, want removed", cStatus)
	}
}

func TestSandboxCreateFailureBlocksManagerStart(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	r.exec(`UPDATE hosts SET container_available = true, container_runtime = 'docker', container_default_image = 'intelligence-sandbox:latest', container_providers = ARRAY['claude'] WHERE name = 'host-1'`)

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", Sandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	wsCmd := r.take(hostclient.CreateWorkspaceKind)
	r.succeed(wsCmd, mustJSON(t, hostclient.CommandResult{WorkspaceID: "ws-fail"}))
	r.reconcile(id)

	sbxCmd := r.take(hostclient.SandboxCreateKind)
	r.exec(`UPDATE commands SET status = 'failed', error = $2, finished_at = now() WHERE id = $1`, sbxCmd.ID, "image not found locally")
	r.reconcile(id)

	var cStatus, cErr string
	if err := r.d.Owner.QueryRow(ctx, `SELECT container_status, container_error FROM grimm_sessions WHERE id = $1`, id).Scan(&cStatus, &cErr); err != nil {
		t.Fatal(err)
	}
	if cStatus != "failed" || !strings.Contains(cErr, "image not found locally") {
		t.Fatalf("got status=%q err=%q", cStatus, cErr)
	}
	var mgrCount int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_managers WHERE session_id = $1`, id).Scan(&mgrCount); err != nil {
		t.Fatal(err)
	}
	if mgrCount != 0 {
		t.Fatalf("manager should not start after sandbox failure, got %d", mgrCount)
	}
}

func TestSandboxConstrainsManagerAndWorkerProviders(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	// host-1 has both claude and codex in its model groups (codex has higher headroom in newRig),
	// but only claude is configured with `intelligence sandbox setup-paseo`.
	r.exec(`UPDATE hosts SET container_available = true, container_runtime = 'docker', container_default_image = 'intelligence-sandbox:latest', container_providers = ARRAY['claude'] WHERE name = 'host-1'`)

	// Creating a sandboxed session with an unwrapped manager provider is rejected with 400.
	_, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:            "host-1",
		Repo:            "/w/app",
		Sandbox:         true,
		ManagerProvider: "codex",
		ManagerModel:    "gpt-6-astra",
	})
	var ge *Error
	if !errors.As(err, &ge) || ge.Status != 400 {
		t.Fatalf("CreateSession with unwrapped manager provider = %v, want 400", err)
	}

	// Create sandboxed session and bring workspace + sandbox container up.
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", Sandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	wsCmd := r.take(hostclient.CreateWorkspaceKind)
	r.succeed(wsCmd, mustJSON(t, hostclient.CommandResult{WorkspaceID: "ws-constrain"}))
	r.reconcile(id)
	sbxCmd := r.take(hostclient.SandboxCreateKind)
	r.succeed(sbxCmd, mustJSON(t, hostclient.CommandResult{SandboxID: "intelligence-sbx-c", ContainerID: "cid-c", SandboxImage: "intelligence-sandbox:latest"}))
	r.reconcile(id)
	mgrCmd := r.take(hostclient.CreateAgentKind)
	r.succeed(mgrCmd, mustJSON(t, hostclient.CommandResult{AgentID: "mgr-c"}))
	r.reconcile(id)

	// Explicitly requesting unwrapped provider codex for a worker is refused (400), never launched unsandboxed.
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Provider: "codex", Task: "Inspect code"}); !errors.As(err, &ge) || ge.Status != 400 {
		t.Fatalf("HireWorker with unwrapped provider codex = %v, want 400", err)
	}

	// Hiring with no explicit provider picks claude (the only sandbox-wrapped provider), never unwrapped codex.
	w, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Task: "Inspect code"})
	if err != nil {
		t.Fatalf("HireWorker researcher in sandbox: %v", err)
	}
	if w.Provider != "claude" {
		t.Fatalf("sandbox worker picked unwrapped provider %q (want claude)", w.Provider)
	}

	// If container_providers becomes empty on the host, hiring refuses with 409 rather than running unsandboxed.
	r.exec(`UPDATE hosts SET container_providers = '{}' WHERE name = 'host-1'`)
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "researcher", Task: "Another check"}); !errors.As(err, &ge) || ge.Status != 409 {
		t.Fatalf("HireWorker with empty container_providers = %v, want 409", err)
	}
}
