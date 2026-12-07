package hostclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

func TestPermissionRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		provider, mode string
		want           bool
	}{
		{"claude", "bypassPermissions", true}, {"codex", "full-access", true}, {"muse", "allowAll", true}, {"antigravity", "full-access", true},
		{"claude", "default", false}, {"claude", "", false}, {"unknown", "full-access", false}, {"unknown", "", false}, {"codex", "auto", false},
	} {
		t.Run(tc.provider+tc.mode, func(t *testing.T) {
			a := paseo.Agent{ID: "a", Provider: tc.provider, CurrentModeID: tc.mode, PendingPermissions: []paseo.Permission{{ID: "p", Name: "Bash"}}}
			var events []PermissionResolution
			denies := 0
			s := PermissionSync{Send: func(_ context.Context, r PermissionResolution) error { events = append(events, r); return nil },
				Deny: func(_ context.Context, agent, id string) error {
					denies++
					if agent != "a" || id != "p" {
						t.Fatal(agent, id)
					}
					return nil
				}}
			for range 2 {
				if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.want {
				if denies != 1 || len(events) != 2 || events[0].Status != "pending" || events[1].Status != "denied" {
					t.Fatal(denies, events)
				}
			} else if denies != 0 || len(events) != 0 {
				t.Fatal(denies, events)
			}
		})
	}
}

func TestPermissionRecoveryRetriesAndAuditsBeforeDeny(t *testing.T) {
	t.Parallel()
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	now := time.Unix(1, 0)
	offline, refuse := true, true
	denies := 0
	var statuses []string
	s := PermissionSync{Now: func() time.Time { return now }, Send: func(_ context.Context, r PermissionResolution) error {
		if offline {
			return errors.New("offline")
		}
		statuses = append(statuses, r.Status)
		return nil
	},
		Deny: func(context.Context, string, string) error {
			denies++
			if refuse {
				return errors.New("refused")
			}
			return nil
		}}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if denies != 0 {
		t.Fatal("denied without durable audit")
	}
	offline = false
	now = now.Add(time.Second)
	if s.Sync(context.Background(), []paseo.Agent{a}) == nil {
		t.Fatal("lost denial error")
	}
	refuse = false
	now = now.Add(time.Second)
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
		t.Fatal(err)
	}
	if denies != 2 || statuses[len(statuses)-1] != "denied" {
		t.Fatal(denies, statuses)
	}
}

func TestPermissionAuditRetriesAfterPromptDisappears(t *testing.T) {
	t.Parallel()
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	now := time.Unix(1, 0)
	denies, finals := 0, 0
	failFinal := true
	s := PermissionSync{Now: func() time.Time { return now }, Send: func(_ context.Context, r PermissionResolution) error {
		if r.Status == "denied" {
			finals++
			if failFinal {
				return errors.New("lost ack")
			}
		}
		return nil
	}, Deny: func(context.Context, string, string) error { denies++; return nil }}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	failFinal = false
	now = now.Add(time.Second)
	if err := s.Sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if denies != 1 || finals != 2 {
		t.Fatal(denies, finals)
	}
}

func TestPermissionRetryBackoffIsPerPromptAndCapped(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	calls, writes := 0, 0
	s := PermissionSync{Now: func() time.Time { return now }, Send: func(context.Context, PermissionResolution) error { writes++; return nil }, Deny: func(context.Context, string, string) error { calls++; return errors.New("reject") }}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	delay := time.Second
	for i := 0; i < 11; i++ {
		before, w := calls, writes
		now = now.Add(delay - time.Nanosecond)
		_ = s.Sync(context.Background(), []paseo.Agent{a})
		if calls != before || writes != w {
			t.Fatal("retry before due", delay, calls, writes)
		}
		now = now.Add(time.Nanosecond)
		_ = s.Sync(context.Background(), []paseo.Agent{a})
		if calls != before+1 || writes != w+1 {
			t.Fatal("missing retry or rewrote intent", delay, calls, writes)
		}
		delay = min(delay*2, 5*time.Minute)
	}
	// Another prompt does not inherit p's backoff.
	a.PendingPermissions = append(a.PendingPermissions, paseo.Permission{ID: "p2"})
	before := calls
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if calls != before+1 {
		t.Fatal("backoff leaked across prompts")
	}
}

func TestPermissionStuckAndCleared(t *testing.T) {
	t.Parallel()
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprint(reject), func(t *testing.T) {
			now := time.Unix(1, 0)
			var last PermissionResolution
			calls := 0
			a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
			s := PermissionSync{Now: func() time.Time { return now }, Send: func(_ context.Context, r PermissionResolution) error { last = r; return nil }, Deny: func(context.Context, string, string) error {
				calls++
				if reject {
					return errors.New("reject")
				}
				return nil
			}}
			_ = s.Sync(context.Background(), []paseo.Agent{a})
			now = now.Add(20 * time.Minute)
			_ = s.Sync(context.Background(), []paseo.Agent{a})
			if last.Status != "stuck" || last.StuckAt.IsZero() || last.FirstSeenAt.IsZero() {
				t.Fatal(last)
			}
			if !reject && calls != 1 {
				t.Fatal("repeated confirmed denial")
			}
			now = now.Add(time.Second)
			_ = s.Sync(context.Background(), nil)
			if last.Status != "cleared" || last.ClearedAt.IsZero() {
				t.Fatal(last)
			}
		})
	}
}

func TestPermissionRewriteDeniesRemovalAndPreservesScratch(t *testing.T) {
	t.Parallel()
	if strings.Contains(permissionRewrite, "literal absolute paths") {
		t.Error("denial still suggests retrying rm with literal absolute paths")
	}
	for _, part := range []string{"Deleting files or directories with rm or rmdir is denied in this mode", "leave git-ignored scratch (.factory-scratch/) in place", "archiving the workspace removes the worktree", "Write/Edit", "split compound shell commands", "git -C", "Do not retry"} {
		if !strings.Contains(permissionRewrite, part) {
			t.Fatal("missing", part)
		}
	}
}

func TestPermissionRetryStopsWhenModeChanges(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	calls := 0
	var last PermissionResolution
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	s := PermissionSync{Now: func() time.Time { return now }, Send: func(_ context.Context, r PermissionResolution) error { last = r; return nil }, Deny: func(context.Context, string, string) error { calls++; return errors.New("reject") }}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	a.CurrentModeID = "default"
	now = now.Add(time.Hour)
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if calls != 1 || last.Status != "error" {
		t.Fatal("acted on a prompt outside never-ask mode", calls, last)
	}
}

func TestPermissionRestartClearsPersistedStuckPrompt(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	var row PermissionResolution
	send := func(_ context.Context, r PermissionResolution) error { row = r; return nil }
	deny := func(context.Context, string, string) error { return nil }
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	s := PermissionSync{Now: func() time.Time { return now }, Send: send, Deny: deny}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	now = now.Add(20 * time.Minute)
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if row.Status != "stuck" {
		t.Fatal(row)
	}
	s = PermissionSync{Now: func() time.Time { return now }, Send: send, Deny: deny,
		Load: func(context.Context) ([]PermissionResolution, error) { return []PermissionResolution{row}, nil }}
	now = now.Add(time.Second)
	if err := s.Sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if row.Status != "cleared" || row.ClearedAt.IsZero() {
		t.Fatal("restart left stale stuck state", row)
	}
}

func TestPermissionRestoreResumesBackoffAndStuckTracking(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	row := PermissionResolution{AgentID: "a", PermissionID: "p", Provider: "claude", Mode: "bypassPermissions", Status: "error",
		FirstSeenAt: now.Add(-20 * time.Minute), At: now, NextRetryAt: now.Add(time.Minute), RetryDelay: time.Minute}
	calls, loads := 0, 0
	s := PermissionSync{Now: func() time.Time { return now },
		Load: func(context.Context) ([]PermissionResolution, error) {
			loads++
			return []PermissionResolution{row}, nil
		},
		Send: func(_ context.Context, r PermissionResolution) error { row = r; return nil },
		Deny: func(context.Context, string, string) error { calls++; return errors.New("reject") }}
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if row.Status != "stuck" || calls != 0 {
		t.Fatal("lost restored age or backoff", row, calls)
	}
	now = now.Add(time.Minute)
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if calls != 1 || row.RetryDelay != 2*time.Minute {
		t.Fatal(row, calls)
	}
	s.Reset()
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if loads != 2 || calls != 1 {
		t.Fatal("reconnect did not restore", loads, calls)
	}
}

func TestPermissionRestoreFailureBlocksRecoveryAndRetries(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	calls, loads := 0, 0
	offline := true
	s := PermissionSync{Now: func() time.Time { return now }, Load: func(context.Context) ([]PermissionResolution, error) {
		loads++
		if offline {
			return nil, errors.New("offline")
		}
		return nil, nil
	},
		Send: func(context.Context, PermissionResolution) error { return nil }, Deny: func(context.Context, string, string) error { calls++; return nil }}
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	if calls != 0 || loads != 1 {
		t.Fatal(calls, loads)
	}
	offline = false
	now = now.Add(time.Second)
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestPermissionRestoreDoesNotReplaceUnuploadedDenial(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	old := PermissionResolution{AgentID: "a", PermissionID: "p", Provider: "claude", Mode: "bypassPermissions", Status: "pending", At: now, FirstSeenAt: now}
	fail := true
	calls := 0
	s := PermissionSync{Now: func() time.Time { return now }, Load: func(context.Context) ([]PermissionResolution, error) { return []PermissionResolution{old}, nil },
		Send: func(_ context.Context, r PermissionResolution) error {
			if fail && r.Status == "denied" {
				return errors.New("lost ack")
			}
			return nil
		},
		Deny: func(context.Context, string, string) error { calls++; return nil }}
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	_ = s.Sync(context.Background(), []paseo.Agent{a})
	fail = false
	now = now.Add(time.Second)
	s.Reset()
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("denied again after restoring stale row", calls)
	}
}

func TestPermissionRestoreKeepsConfirmedDenialAndOriginalAge(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	row := PermissionResolution{AgentID: "a", PermissionID: "p", Provider: "claude", Mode: "bypassPermissions", Status: "denied",
		At: now, FirstSeenAt: now.Add(-time.Hour), DeniedAt: now.Add(-19 * time.Minute)}
	s := PermissionSync{Now: func() time.Time { return now }, Load: func(context.Context) ([]PermissionResolution, error) { return []PermissionResolution{row}, nil },
		Send: func(_ context.Context, r PermissionResolution) error { row = r; return nil },
		Deny: func(context.Context, string, string) error { t.Fatal("repeated restored confirmed denial"); return nil }}
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", PendingPermissions: []paseo.Permission{{ID: "p"}}}
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
		t.Fatal(err)
	}
	if row.Status != "denied" {
		t.Fatal("escalated before 20 minutes since denial", row)
	}
	now = now.Add(time.Minute)
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
		t.Fatal(err)
	}
	if row.Status != "stuck" {
		t.Fatal("lost denial age across restart", row)
	}
}

// toolResultsFixture is a Claude config directory holding, for an agent working in cwd with
// session sid, its own persisted tool output, another session's, and files beside its own.
func toolResultsFixture(t *testing.T) (claudeDir, cwd, sid, own string) {
	t.Helper()
	claudeDir = filepath.Join(t.TempDir(), "claude")
	cwd, sid = "/w/repo.wt/run-1", "11111111-2222-4333-8444-555555555555"
	project := filepath.Join(claudeDir, "projects", "-w-repo-wt-run-1")
	own = filepath.Join(project, sid, "tool-results", "b1.txt")
	for _, f := range []string{own,
		filepath.Join(project, "99999999-2222-4333-8444-555555555555", "tool-results", "b2.txt"), // another session's
		filepath.Join(project, sid+".jsonl"),                                                     // its own transcript
		filepath.Join(project, sid, "subagents", "agent-1.jsonl"),                                // beside tool-results
		filepath.Join(claudeDir, "projects", "-w-other", sid, "tool-results", "b3.txt"),          // another project's
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("output\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// a link in its own tool-results that leads out of it
	if err := os.Symlink(filepath.Join(project, sid+".jsonl"), filepath.Join(project, sid, "tool-results", "link.txt")); err != nil {
		t.Fatal(err)
	}
	return claudeDir, cwd, sid, own
}

// An unattended Claude agent may read its own persisted tool output (Claude Code saves a large
// result under ~/.claude/projects/<project>/<session>/tool-results/ and tells the agent to read
// it), so that prompt is allowed and not audited as a denial. Every other path, another session's
// output, and any shell command that does more than read are still denied.
func TestPermissionAllowsOnlyTheAgentsOwnToolResults(t *testing.T) {
	t.Parallel()
	claudeDir, cwd, sid, own := toolResultsFixture(t)
	project := filepath.Join(claudeDir, "projects", "-w-repo-wt-run-1")
	otherSession := filepath.Join(project, "99999999-2222-4333-8444-555555555555", "tool-results", "b2.txt")
	read := func(path string) paseo.Permission {
		return paseo.Permission{ID: "p", Name: "Read", Input: paseo.PermissionInput{FilePath: path}}
	}
	bash := func(command string) paseo.Permission {
		return paseo.Permission{ID: "p", Name: "Bash", Input: paseo.PermissionInput{Command: command}}
	}
	for _, tc := range []struct {
		name    string
		request paseo.Permission
		session string
		allow   bool
	}{
		{"own file", read(own), sid, true},
		{"own file, shell cat", bash("cat " + own), sid, true},
		{"own file, quoted pipeline", bash("jq -r '.items[] | .name' '" + own + "' | head -n 20"), sid, true},
		{"own file, grep", bash("grep -n 'error' " + own + " | wc -l"), sid, true},
		{"own file, tail", bash("tail -c 2000 " + own), sid, true},
		{"another session's file", read(otherSession), sid, false},
		{"another session's file, shell", bash("cat " + otherSession), sid, false},
		{"another project's file", read(filepath.Join(claudeDir, "projects", "-w-other", sid, "tool-results", "b3.txt")), sid, false},
		{"its own transcript beside it", read(filepath.Join(project, sid+".jsonl")), sid, false},
		{"a sibling directory", read(filepath.Join(project, sid, "subagents", "agent-1.jsonl")), sid, false},
		{"a traversal out of tool-results", read(filepath.Join(project, sid, "tool-results") + "/../subagents/agent-1.jsonl"), sid, false},
		{"the directory itself", read(filepath.Join(project, sid, "tool-results")), sid, false},
		{"a link out of tool-results", read(filepath.Join(project, sid, "tool-results", "link.txt")), sid, false},
		{"a relative path", read("tool-results/b1.txt"), sid, false},
		{"no session known", read(own), "", false},
		{"a write to its own file", paseo.Permission{ID: "p", Name: "Write", Input: paseo.PermissionInput{FilePath: own}}, sid, false},
		{"own file and another file", bash("cat " + own + " /etc/passwd"), sid, false},
		{"own file, then another command", bash("cat " + own + "; rm -rf x"), sid, false},
		{"own file, redirected", bash("cat " + own + " > out.txt"), sid, false},
		{"own file, substituted", bash("cat $(echo " + own + ")"), sid, false},
		{"own file, expanded in double quotes", bash("cat \"" + own + "$HOME\""), sid, false},
		{"own file, glob", bash("cat " + filepath.Join(project, "*", "tool-results", "b1.txt")), sid, false},
		{"own file, other command", bash("python3 " + own), sid, false},
		{"own file, grep patterns from another file", bash("grep -f /etc/passwd " + own), sid, false},
		{"own file, relative file beside it", bash("cat " + own + " .env"), sid, false},
		{"own file, jq reading another file", bash("jq --rawfile x /etc/passwd . " + own), sid, false},
		{"own file, background", bash("cat " + own + " &"), sid, false},
		// jq's module system loads data and code from any directory a filter names
		{"own file, jq importing data from another directory", bash("jq 'import \"other\" as $x {search: \"/etc\"}; $x' " + own), sid, false},
		{"own file, jq including code from another directory", bash("jq 'include \"other\" {search: \"/etc\"}; .' " + own), sid, false},
		{"own file, jq importing a module", bash("jq 'import \"other\" as o; o::f' " + own), sid, false},
		{"own file, jq module metadata", bash("jq '\"other\" | modulemeta' " + own), sid, false},
		{"own file, jq filter after an option", bash("jq -r 'include \"x\"; .' " + own), sid, false},
		// jq takes only read-only flags it is known to have: --run-tests runs the file as jq programs
		{"own file, jq running it as tests", bash("jq --run-tests x " + own), sid, false},
		{"own file, jq running it as tests, short", bash("jq --run-tests " + own), sid, false},
		{"own file, jq unknown flag", bash("jq --some-future-flag . " + own), sid, false},
		{"own file, jq unknown short flag", bash("jq -Z . " + own), sid, false},
		{"own file, jq -0 is a filter, not a flag", bash("jq -0 /etc/hostname " + own), sid, false},
		{"own file, jq flag not on its list", bash("jq --seq . " + own), sid, false},
		{"own file, jq read-only flags", bash("jq -rc --sort-keys --tab -S . " + own), sid, true},
		{"own file, jq null input then slurp", bash("jq -n --slurp --raw-output0 . " + own), sid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "bypassPermissions", Cwd: cwd,
				Persistence: paseo.Persistence{SessionID: tc.session}, PendingPermissions: []paseo.Permission{tc.request}}
			var events []PermissionResolution
			allows, denies := 0, 0
			s := PermissionSync{ClaudeDir: claudeDir,
				Send: func(_ context.Context, r PermissionResolution) error { events = append(events, r); return nil },
				Deny: func(context.Context, string, string) error { denies++; return nil },
				Allow: func(_ context.Context, agent, id string) error {
					if agent != "a" || id != "p" {
						t.Fatal(agent, id)
					}
					allows++
					return nil
				}}
			for range 2 {
				if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.allow {
				if allows != 1 || denies != 0 || len(events) != 0 {
					t.Fatalf("allows=%d denies=%d events=%v, want one allow and nothing audited", allows, denies, events)
				}
			} else if allows != 0 || denies != 1 {
				t.Fatalf("allows=%d denies=%d, want a denial", allows, denies)
			}
		})
	}
}

// An agent that asks with a mode other than its never-ask one is left to Zach, even for its own
// tool output; a failed allow is retried on the next pass.
func TestPermissionOwnToolResultsOnlyUnattendedAndRetried(t *testing.T) {
	t.Parallel()
	claudeDir, cwd, sid, own := toolResultsFixture(t)
	request := paseo.Permission{ID: "p", Name: "Read", Input: paseo.PermissionInput{FilePath: own}}
	a := paseo.Agent{ID: "a", Provider: "claude", CurrentModeID: "default", Cwd: cwd,
		Persistence: paseo.Persistence{SessionID: sid}, PendingPermissions: []paseo.Permission{request}}
	allows, fail := 0, true
	s := PermissionSync{ClaudeDir: claudeDir, Send: func(context.Context, PermissionResolution) error { return nil },
		Deny: func(context.Context, string, string) error { t.Fatal("denied"); return nil },
		Allow: func(context.Context, string, string) error {
			allows++
			if fail {
				return errors.New("daemon away")
			}
			return nil
		}}
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil || allows != 0 {
		t.Fatalf("attended agent: allows=%d err=%v", allows, err)
	}
	a.CurrentModeID = "bypassPermissions"
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err == nil || allows != 1 {
		t.Fatalf("failed allow: allows=%d err=%v", allows, err)
	}
	fail = false
	if err := s.Sync(context.Background(), []paseo.Agent{a}); err != nil || allows != 2 {
		t.Fatalf("retried allow: allows=%d err=%v", allows, err)
	}
}
