package grimm

import (
	"strings"
	"testing"
)

// Workers share one session worktree, so a worker that deletes the whole .factory-scratch/
// (as some repos' AGENTS.md cleanup rules say) wipes its live peers' files. Every worker
// prompt scopes scratch space to the worker's own subdirectory, and the manager clears the
// whole directory only after every worker is archived.
func TestGrimmPromptsScopeScratchPerWorker(t *testing.T) {
	t.Parallel()
	sess := Session{
		ID:         "11111111-1111-4111-8111-111111111111",
		Host:       "host-1",
		Repo:       "/w/desk",
		Branch:     "grimm/11111111",
		MaxWorkers: 10,
		MaxDepth:   2,
	}

	workers := map[string]string{
		"flat worker": workerPrompt(sess, "hermes", "researcher", "Read files", nil, []string{SeedDirective}),
		"lead worker": workerTreePrompt(sess, Spot{Name: "athena", Role: "lead", Task: "Split", Budget: 3}, nil, []string{SeedDirective}),
		"sub-worker":  workerTreePrompt(sess, Spot{Name: "iris", Role: "researcher", Task: "Part", Parent: "athena", Depth: 1}, nil, []string{SeedDirective}),
	}
	names := map[string]string{"flat worker": "hermes", "lead worker": "athena", "sub-worker": "iris"}
	for label, p := range workers {
		for _, want := range []string{
			"This worktree is shared with other live workers.",
			"Put temporary files only under `.factory-scratch/" + names[label] + "/`",
			"delete only that subdirectory",
			"never the whole `.factory-scratch/` or a peer's files",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing scratch rule %q", label, want)
			}
		}
	}

	mp := managerPrompt(sess, []string{SeedDirective}, []string{"Investigate"})
	for _, want := range []string{
		"This worktree is shared with other live workers.",
		"`.factory-scratch/<worker-name>/`",
		"remove `.factory-scratch/` only after all workers are archived",
		"never the whole `.factory-scratch/` or a worker's files",
	} {
		if !strings.Contains(mp, want) {
			t.Errorf("managerPrompt missing scratch rule %q", want)
		}
	}

	if v := CurrentPromptVersion(); v < 6 {
		t.Errorf("CurrentPromptVersion() = %d, want a new version (>= 6) for the scratch rule", v)
	}
	note := PromptUpdateSummary(5)
	for _, want := range []string{".factory-scratch/<worker-name>/", "only after all workers are archived"} {
		if !strings.Contains(note, want) {
			t.Errorf("PromptUpdateSummary(5) missing %q: %s", want, note)
		}
	}
}
