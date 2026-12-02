package workflow

import (
	"strings"
	"testing"
)

func TestDependencyConditionNormalization(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":              DependencyOnSuccess,
		"on_success":    DependencyOnSuccess,
		"ON_SUCCESS":    DependencyOnSuccess,
		"on_any_finish": DependencyOnAnyFinish,
	} {
		got, err := normalizeDependencyCondition(in)
		if err != nil || got != want {
			t.Errorf("normalizeDependencyCondition(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := normalizeDependencyCondition("invalid"); err == nil {
		t.Error("expected invalid dependency condition to fail")
	}
}

func TestExtractCommitSHAsAndFormatDependencyContext(t *testing.T) {
	t.Parallel()
	shas := extractCommitSHAs("Landed 1234567890abcdef1234567890abcdef12345678 and deadbeef1234 on main (issue 12345678).")
	if len(shas) != 2 || shas[0] != "1234567890abcdef1234567890abcdef12345678" || shas[1] != "deadbeef1234" {
		t.Fatalf("extractCommitSHAs = %v, want 2 hex SHAs", shas)
	}
	ctxText := formatDependencyContext([]DependencyOutcome{{
		ID:           "11111111-1111-4111-8111-111111111111",
		Kind:         "run",
		WorkflowName: "Factory Task",
		Title:        "Set up repo",
		Status:       Succeeded,
		Condition:    DependencyOnSuccess,
		Host:         "host-1",
		Repo:         "/w/app",
		Branch:       "wf-setup",
		Summary:      "Cloned repo and landed deadbeef1234.",
		SHAs:         shas,
	}})
	for _, want := range []string{"Upstream dependencies", "11111111-1111-4111-8111-111111111111", "host-1", "/w/app", "deadbeef1234", "Cloned repo"} {
		if !strings.Contains(ctxText, want) {
			t.Errorf("formatDependencyContext missing %q:\n%s", want, ctxText)
		}
	}
	prompt, err := OrchestratorPrompt("Factory Task", Starting, Vars{
		Run:          "22222222-2222-4222-8222-222222222222",
		Input:        "Build feature",
		Dependencies: ctxText,
	})
	if err != nil {
		t.Fatalf("OrchestratorPrompt: %v", err)
	}
	if !strings.Contains(prompt, "Upstream dependencies") || !strings.Contains(prompt, "deadbeef1234") {
		t.Errorf("OrchestratorPrompt missing dependency context:\n%s", prompt)
	}
}

func TestRankReportedRepos(t *testing.T) {
	t.Parallel()
	dirs := []string{"/a/alpha", "/w/infra/notes-archive", "/b/notes", "/c/zeta"}
	for i := range 20 {
		dirs = append(dirs, "/z/repo-"+string(rune('a'+i)))
	}
	got, more := rankReportedRepos("example/notes", dirs, 15)
	if len(got) != 15 || more != len(dirs)-15 {
		t.Fatalf("rankReportedRepos = %d shown, %d more; want 15 shown, %d more", len(got), more, len(dirs)-15)
	}
	if got[0] != "/b/notes" || got[1] != "/w/infra/notes-archive" {
		t.Fatalf("rankReportedRepos order = %v, want the basename match then the substring match first", got[:3])
	}
	if s := reportedReposHint("/missing", nil); !strings.Contains(s, "none") {
		t.Fatalf("hint with no repos = %q, want it to say the host reports none", s)
	}
	if s := reportedReposHint("example/notes", dirs); !strings.Contains(s, "/b/notes") || !strings.Contains(s, "9 more") {
		t.Fatalf("hint = %q, want the best match and the count left out", s)
	}
}
