package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/promptcache"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

type localCheckoutEngine struct {
	workDir string
	env     []string
}

type noopNet struct{}

func (noopNet) Create(context.Context, string, netfw.Policy) (netfw.Network, error) {
	return netfw.Network{}, nil
}
func (noopNet) Remove(context.Context, string) error { return nil }

func (e *localCheckoutEngine) Run(context.Context, ContainerSpec) error          { return nil }
func (e *localCheckoutEngine) Stop(context.Context, string, time.Duration) error { return nil }
func (e *localCheckoutEngine) RemoveRun(context.Context, string) error           { return nil }
func (e *localCheckoutEngine) Running(context.Context, string) (bool, error)     { return true, nil }
func (e *localCheckoutEngine) Exec(ctx context.Context, _, _, dir string, argv []string) (ExecResult, error) {
	hostDir := e.workDir
	if rel, ok := strings.CutPrefix(dir, WorkDir); ok {
		rel = strings.TrimPrefix(rel, "/")
		if rel != "" {
			hostDir = filepath.Join(e.workDir, rel)
		}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = hostDir
	cmd.Env = e.env
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ExecResult{ExitCode: 0, Output: string(out)}, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ExecResult{ExitCode: ee.ExitCode(), Output: string(out)}, nil
	}
	return ExecResult{ExitCode: -1, Output: string(out)}, err
}

func TestParseDirectReview(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		reply     string
		wantPass  bool
		blockers  int
		followups int
	}{
		{
			name: "pass with followups",
			reply: "Reviewed diff.\n\n" +
				"VERDICT: PASS\n" +
				"SUMMARY: Clean fix with targeted regression tests.\n" +
				"BLOCKERS:\n- none\n" +
				"FOLLOWUPS:\n- Consider renaming helper var x to count\n- Add a brief comment on edge case\n",
			wantPass:  true,
			blockers:  0,
			followups: 2,
		},
		{
			name: "fail with blockers and followups",
			reply: "VERDICT: FAIL\n" +
				"SUMMARY: Missing nil guard and untested error path.\n" +
				"BLOCKERS:\n- Nil pointer dereference in handler when payload is empty\n- Missing test covering retry cap exhaustion\n" +
				"FOLLOWUPS:\n- Nit: sort imports alphabetically\n",
			wantPass:  false,
			blockers:  2,
			followups: 1,
		},
		{
			name: "json pass",
			reply: "```json\n" +
				`{"verdict":"pass","summary":"Looks solid","blockers":[],"followups":["minor wording nit"]}` +
				"\n```",
			wantPass:  true,
			blockers:  0,
			followups: 1,
		},
		{
			name:      "json fail",
			reply:     `{"verdict":"fail","summary":"SQL injection risk","blockers":["Unparameterized query in store.go"],"followups":[]}`,
			wantPass:  false,
			blockers:  1,
			followups: 0,
		},
		{
			name:      "fail closed on missing verdict",
			reply:     "Everything looks mostly okay I think.",
			wantPass:  false,
			blockers:  1,
			followups: 0,
		},
		{
			name: "fail closed when pass contradicts blockers",
			reply: "VERDICT: PASS\n" +
				"SUMMARY: Mostly fine\n" +
				"BLOCKERS:\n- Race condition in cache map\n",
			wantPass:  false,
			blockers:  1,
			followups: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ParseDirectReview(tc.reply)
			if got.Pass != tc.wantPass {
				t.Fatalf("Pass = %v, want %v (got %+v)", got.Pass, tc.wantPass, got)
			}
			if len(got.Blockers) != tc.blockers {
				t.Errorf("len(Blockers) = %d (%v), want %d", len(got.Blockers), got.Blockers, tc.blockers)
			}
			if len(got.Followups) != tc.followups {
				t.Errorf("len(Followups) = %d (%v), want %d", len(got.Followups), got.Followups, tc.followups)
			}
		})
	}
}

func TestDefaultDirectChecks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "preflight"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	makefile := "lint-go:\n\t@true\ntest-unit:\n\t@true\ntest-affected:\n\t@true\n"
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(makefile), 0o644); err != nil {
		t.Fatal(err)
	}
	got := DefaultDirectChecks(dir)
	want := []string{"preflight", "lint-go", "test-unit", "test-affected"}
	if len(got) != len(want) {
		t.Fatalf("DefaultDirectChecks = %v, want %v", got, want)
	}
	for i, w := range want {
		if got[i].Name != w {
			t.Errorf("check[%d].Name = %q, want %q", i, got[i].Name, w)
		}
		if !got[i].Required {
			t.Errorf("check[%d] (%s) must be Required", i, w)
		}
	}

	empty := t.TempDir()
	if got := DefaultDirectChecks(empty); len(got) != 0 {
		t.Fatalf("empty dir checks = %v, want none", got)
	}
}

func TestDirectMergeRef(t *testing.T) {
	t.Parallel()
	const runID = "11111111-2222-3333-4444-555555555555"
	ref, err := DirectMergeRef("main", runID)
	if err != nil || ref != "refs/heads/merge/main/"+runID {
		t.Fatalf("DirectMergeRef(main) = %q, %v", ref, err)
	}
	for _, bad := range [][2]string{
		{"", runID},
		{"../main", runID},
		{"-main", runID},
		{"main", "not-a-uuid"},
	} {
		if got, err := DirectMergeRef(bad[0], bad[1]); err == nil {
			t.Errorf("DirectMergeRef(%q, %q) = %q, want error", bad[0], bad[1], got)
		}
	}
}

func directTestEnv(t *testing.T) []string {
	t.Helper()
	return append(gateEnv(t),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
}

func TestRunDirectChecksPassAndTruncatedFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := directTestEnv(t)
	if _, err := git(t.Context(), env, dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, dir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, dir, "commit", "-q", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	head, err := git(t.Context(), env, dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Dirty working tree edit must NOT affect the clean scratch check of head.
	if err := os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	checks := []GateCheck{
		{Name: "preflight", Run: "grep -q '^hello$' ok.txt", Required: true, Timeout: time.Minute},
		{Name: "test-unit", Run: "test -f ok.txt", Required: true, Timeout: time.Minute},
	}
	res, err := RunDirectChecks(t.Context(), env, dir, head, filepath.Join(t.TempDir(), "s1"), checks)
	if err != nil {
		t.Fatalf("RunDirectChecks pass: %v", err)
	}
	if !res.Passed || res.FailedCheck != "" || len(res.Checks) != 2 {
		t.Fatalf("unexpected pass result: %+v", res)
	}

	// Failure must stop fast, redact secrets, and truncate long output.
	longNoise := strings.Repeat("x", 20000)
	fakeToken := "igt_" + strings.Repeat("a", 40)
	failChecks := []GateCheck{
		{Name: "preflight", Run: "true", Required: true, Timeout: time.Minute},
		{Name: "lint-go", Run: "printf '%s\\nFAIL: " + fakeToken + "\\n' '" + longNoise + "'; exit 1", Required: true, Timeout: time.Minute},
		{Name: "test-unit", Run: "echo should-not-run", Required: true, Timeout: time.Minute},
	}
	res, err = RunDirectChecks(t.Context(), env, dir, head, filepath.Join(t.TempDir(), "s2"), failChecks)
	if err != nil {
		t.Fatalf("RunDirectChecks fail: %v", err)
	}
	if res.Passed || res.FailedCheck != "lint-go" {
		t.Fatalf("want failed lint-go, got %+v", res)
	}
	if res.Checks[2].Result != GateSkipped {
		t.Errorf("check after failure should be skipped, got %s", res.Checks[2].Result)
	}
	if len(res.Feedback) == 0 || len(res.Feedback) > maxDirectCheckFeedback+300 {
		t.Errorf("Feedback length = %d, want bounded <= %d", len(res.Feedback), maxDirectCheckFeedback+300)
	}
	if strings.Contains(res.Feedback, fakeToken) {
		t.Errorf("Feedback leaked secret token: %q", res.Feedback)
	}

	// Exercise the `intelligence runner direct-check` CLI entrypoint too.
	outDir := filepath.Join(t.TempDir(), "dc-out")
	checksJSON, _ := json.Marshal(checks)
	var out, errb bytes.Buffer
	workRoot := t.TempDir()
	repoName := "app"
	repoDir := filepath.Join(workRoot, repoName)
	if _, err := git(t.Context(), env, workRoot, "clone", "-q", dir, repoDir); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{
		EnvRunID:              "11111111-2222-3333-4444-555555555555",
		EnvBranch:             "main",
		EnvWork:               workRoot,
		EnvRepo:               "file:///example/" + repoName + ".git",
		EnvDirectChecksJSON:   string(checksJSON),
		"PATH":                os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	if code := Main(t.Context(), []string{"direct-check", "--sha", head, "--out", outDir}, func(k string) string { return envMap[k] }, &out, &errb); code != 0 {
		t.Fatalf("Main direct-check exited %d: %s", code, errb.String())
	}
	gotCLI, err := ReadDirectCheckResult(outDir)
	if err != nil || !gotCLI.Passed || gotCLI.Head != head {
		t.Fatalf("ReadDirectCheckResult: %+v, %v", gotCLI, err)
	}
}

func TestManagerDirectTurnAndMergePush(t *testing.T) {
	t.Parallel()
	const runID = "11111111-2222-3333-4444-555555555555"
	env := directTestEnv(t)

	root := t.TempDir()
	src := filepath.Join(root, "src")
	bare := filepath.Join(root, "app.git")
	if _, err := git(t.Context(), env, root, "init", "-q", "-b", "main", src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, src, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, src, "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, root, "clone", "-q", "--bare", src, bare); err != nil {
		t.Fatal(err)
	}

	stateDir, err := os.MkdirTemp("", "direct-mgr-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	runDir := filepath.Join(stateDir, strings.ReplaceAll(runID, "-", "")[:12])
	workDir := filepath.Join(runDir, "work")
	checkout := filepath.Join(workDir, "app")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, workDir, "clone", "-q", bare, checkout); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "feature.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, checkout, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), env, checkout, "commit", "-q", "-m", "add feature"); err != nil {
		t.Fatal(err)
	}
	head, err := git(t.Context(), env, checkout, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	daemon := paseotest.New(t, "test-token")
	var createReqs []map[string]any
	daemon.RefuseCreateAgent(func(msg map[string]any) string {
		createReqs = append(createReqs, msg)
		return ""
	})
	pc, err := paseo.Dial(t.Context(), paseo.Target{URL: daemon.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	eng := &localCheckoutEngine{workDir: workDir, env: env}
	m, err := NewManager(HostConfig{
		StateDir:   stateDir,
		Server:     "http://127.0.0.1:1",
		Key:        func() (string, error) { return "k", nil },
		Engine:     eng,
		Network:    noopNet{},
		Policy:     netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		GatewayURL: "https://gateway.invalid:8443",
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	r := &run{
		dir:   runDir,
		paseo: pc,
		st: state{
			RunID:     runID,
			Container: "ctr-direct-test",
			Repo:      "file://" + bare,
			Base:      "main",
			Paseo:     true,
		},
	}
	r.ready.Store(true)
	m.mu.Lock()
	m.runs[runID] = r
	m.mu.Unlock()

	// Background helper moves newly running agents in paseotest to idle so DirectTurn's Go wait
	// observes real running -> idle completion transitions.
	doneWatch := make(chan struct{})
	t.Cleanup(func() { close(doneWatch) })
	go func() {
		tk := time.NewTicker(25 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-doneWatch:
				return
			case <-tk.C:
				for _, a := range daemon.Agents() {
					if id, _ := a["id"].(string); id != "" && a["status"] == "running" {
						daemon.MoveAgent(id, "idle")
					}
				}
			}
		}
	}()

	// 1. Initial Builder turn spawns a new agent and reads HEAD/Base/Ahead/Dirty.
	bRes, err := m.DirectTurn(t.Context(), DirectTurnSpec{
		RunID:     runID,
		CommandID: "cmd-build-1",
		Role:      DirectRoleBuilder,
		Prompt:    "Implement feature",
		Title:     "Builder",
		Provider:  "claude",
		Model:     "claude-opus-5-6",
		Timeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("DirectTurn builder: %v", err)
	}
	if bRes.AgentID == "" || bRes.Head != head || bRes.Dirty || bRes.Ahead != 1 {
		t.Fatalf("unexpected builder result: %+v (want head %s)", bRes, head)
	}

	// 2. Retry feeds failure back to the SAME Builder agent via ReuseAgentID.
	daemon.SetTimeline(bRes.AgentID, "e1", paseotest.Entry(1, 1, paseotest.Message("assistant_message", "Fixed lint error.")))
	bRetry, err := m.DirectTurn(t.Context(), DirectTurnSpec{
		RunID:        runID,
		CommandID:    "cmd-build-2",
		Role:         DirectRoleBuilder,
		ReuseAgentID: bRes.AgentID,
		Prompt:       "Fix failing lint-go check",
		Timeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("DirectTurn builder retry: %v", err)
	}
	if bRetry.AgentID != bRes.AgentID {
		t.Fatalf("retry created new agent %q, want reused %q", bRetry.AgentID, bRes.AgentID)
	}
	if !strings.Contains(bRetry.Reply, "Fixed lint error.") {
		t.Errorf("reply = %q, want assistant message", bRetry.Reply)
	}

	// 3. Reviewer turn spawns a FRESH independent agent distinct from Builder (and uses codex full-access mode cleanly).
	rRes, err := m.DirectTurn(t.Context(), DirectTurnSpec{
		RunID:          runID,
		CommandID:      "cmd-review-1",
		Role:           DirectRoleReviewer,
		ExcludeAgentID: bRes.AgentID,
		Prompt:         "Review verified diff",
		Title:          "Reviewer (round 1)",
		Provider:       "codex",
		Model:          "gpt-6.2-sol",
		Timeout:        10 * time.Second,
	})
	if err != nil {
		t.Fatalf("DirectTurn reviewer: %v", err)
	}
	if rRes.AgentID == "" || rRes.AgentID == bRes.AgentID {
		t.Fatalf("reviewer agent %q must be fresh and distinct from builder %q", rRes.AgentID, bRes.AgentID)
	}
	if len(createReqs) != 2 {
		t.Fatalf("expected 2 agent.create.request calls, got %d", len(createReqs))
	}
	bCfg, _ := createReqs[0]["config"].(map[string]any)
	rCfg, _ := createReqs[1]["config"].(map[string]any)
	if bCfg["modeId"] != paseo.UnattendedMode("claude") {
		t.Errorf("builder modeId = %v, want %s", bCfg["modeId"], paseo.UnattendedMode("claude"))
	}
	if bEnv, _ := createReqs[0]["env"].(map[string]any); bEnv[promptcache.MainEnv] != promptcache.Long {
		t.Errorf("builder claude promptcache env = %v, want %s", bEnv, promptcache.Long)
	}
	if rCfg["modeId"] != paseo.UnattendedMode("codex") {
		t.Errorf("reviewer modeId = %v, want %s", rCfg["modeId"], paseo.UnattendedMode("codex"))
	}
	if _, hasEnv := createReqs[1]["env"]; hasEnv {
		t.Errorf("codex reviewer should not set claude promptcache env: %v", createReqs[1]["env"])
	}

	// 4. MergePush pushes exact <sha>:refs/heads/merge/main/<runID> to origin.
	pRes, err := m.MergePush(t.Context(), MergePushSpec{
		RunID:  runID,
		Sha:    head,
		Target: "main",
	})
	if err != nil {
		t.Fatalf("MergePush: %v", err)
	}
	if !pRes.Pushed || pRes.Ref != "refs/heads/merge/main/"+runID || pRes.Sha != head {
		t.Fatalf("unexpected MergePush result: %+v", pRes)
	}
	pushedSha, err := git(t.Context(), env, bare, "rev-parse", "refs/heads/merge/main/"+runID)
	if err != nil || pushedSha != head {
		t.Fatalf("remote merge ref = %q (%v), want %s", pushedSha, err, head)
	}
}

func TestWaitDirectAgentIdleWaitsForStaleIdleTransition(t *testing.T) {
	t.Parallel()
	daemon := paseotest.New(t, "test-token")
	pc, err := paseo.Dial(t.Context(), paseo.Target{URL: daemon.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	// Create an agent that starts idle with 1 prior assistant reply (simulating a reused Builder
	// right after SendMessage before Paseo flips status from stale "idle" to "running").
	ag, err := pc.CreateAgent(t.Context(), paseo.CreateAgent{
		Cwd:      "/work/app",
		Provider: "claude",
		Title:    "Builder",
		Prompt:   "first turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon.SetTimeline(ag.ID, "e1", paseotest.Entry(1, 1, paseotest.Message("assistant_message", "Prior failing turn.")))
	daemon.MoveAgent(ag.ID, "idle")

	before := countAssistantMessages(t.Context(), pc, ag.ID)
	if before != 1 {
		t.Fatalf("baseline assistant count = %d, want 1", before)
	}

	type waitOut struct {
		status string
		err    error
	}
	done := make(chan waitOut, 1)
	go func() {
		st, werr := waitDirectAgentIdle(t.Context(), pc, ag.ID, false, before, 15*time.Millisecond)
		done <- waitOut{status: st, err: werr}
	}()

	// Must NOT return prematurely during multiple polls while still in stale "idle".
	select {
	case got := <-done:
		t.Fatalf("waitDirectAgentIdle returned prematurely on stale idle: %+v", got)
	case <-time.After(60 * time.Millisecond):
	}

	// Now Paseo transitions the reused agent to "running", emits the new reply, and returns to "idle".
	daemon.MoveAgent(ag.ID, "running")
	time.Sleep(35 * time.Millisecond)
	select {
	case got := <-done:
		t.Fatalf("waitDirectAgentIdle returned while agent was running: %+v", got)
	default:
	}

	daemon.SetTimeline(ag.ID, "e1",
		paseotest.Entry(1, 1, paseotest.Message("assistant_message", "Prior failing turn.")),
		paseotest.Entry(2, 2, paseotest.Message("assistant_message", "Fixed on retry.")),
	)
	daemon.MoveAgent(ag.ID, "idle")

	select {
	case got := <-done:
		if got.err != nil || got.status != "idle" {
			t.Fatalf("waitDirectAgentIdle = (%q, %v), want (idle, nil)", got.status, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitDirectAgentIdle did not return after running -> idle transition")
	}
	if reply := readLastAssistantReply(t.Context(), pc, ag.ID); reply != "Fixed on retry." {
		t.Fatalf("readLastAssistantReply = %q, want %q", reply, "Fixed on retry.")
	}
}
