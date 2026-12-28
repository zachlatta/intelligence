package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// deliveryAnswers are GitHub's answers, by address, about a branch at tip that has a delivery base..landed
// and two commits since.
func deliveryAnswers(base, landed, middle, tip string) map[string]map[string]any {
	named := func(sha string) map[string]any { return map[string]any{"sha": sha} }
	commit := func(sha, parent, message string) any {
		return map[string]any{"sha": sha, "parents": []any{named(parent)}, "commit": map[string]any{"message": message}}
	}
	compared := func(from string, total int, commits ...any) map[string]any {
		return map[string]any{"status": "ahead", "base_commit": named(from), "merge_base_commit": named(from), "total_commits": total, "commits": append([]any{}, commits...)}
	}
	tree := func(files ...string) map[string]any {
		entries := []any{map[string]any{"path": "dir", "mode": "040000", "type": "tree", "sha": "d"}}
		for _, f := range files {
			path, sha, _ := strings.Cut(f, "=")
			entries = append(entries, map[string]any{"path": path, "mode": "100644", "type": "blob", "sha": sha})
		}
		return map[string]any{"sha": "t", "truncated": false, "tree": entries}
	}
	return map[string]map[string]any{
		"/branches/main":     {"commit": named(tip)},
		"/commits/" + landed: named(landed),
		"/compare/" + landed + "..." + tip + "?per_page=1":           compared(landed, 2),
		"/compare/" + base + "..." + landed + "?per_page=100&page=1": compared(base, 1, commit(landed, base, "change")),
		"/compare/" + landed + "..." + tip + "?per_page=100&page=1":  compared(landed, 2, commit(middle, landed, "more")),
		"/compare/" + landed + "..." + tip + "?per_page=100&page=2":  compared(landed, 2, commit(tip, middle, "Revert \"more\"\n\nThis reverts commit "+middle+".")),
		"/compare/" + landed + "..." + tip + "?per_page=100&page=3":  compared(landed, 2),
		"/git/trees/" + base + "?recursive=1":                        tree("dir/a=1"),
		"/git/trees/" + landed + "?recursive=1":                      tree("dir/a=2", "b=1"),
		"/git/trees/" + tip + "?recursive=1":                         tree("dir/a=3", "b=1"),
	}
}

func deliveryGitHub(t *testing.T, answers map[string]map[string]any) PublicGitHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a public repository was asked with a login")
		}
		body, ok := answers[strings.TrimPrefix(r.URL.RequestURI(), "/repos/acme/app")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return PublicGitHub{API: srv.URL}
}

// TestPublicGitHubDelivery: the whole of what the branch has is read, at one tip, or nothing is.
func TestPublicGitHubDelivery(t *testing.T) {
	t.Parallel()
	base, landed, middle, tip := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	own := []workflow.BranchCommit{{SHA: landed, Parents: []string{base}, Message: "change"}}
	read := func(answers map[string]map[string]any) (workflow.BranchReading, error) {
		return deliveryGitHub(t, answers).Delivery(t.Context(), queueRepo, "main", base, landed)
	}
	got, err := read(deliveryAnswers(base, landed, middle, tip))
	want := workflow.BranchReading{Tip: tip, Contains: true, Own: own,
		Since: []workflow.BranchCommit{{SHA: middle, Parents: []string{landed}, Message: "more"},
			{SHA: tip, Parents: []string{middle}, Message: "Revert \"more\"\n\nThis reverts commit " + middle + "."}},
		Before: map[string]string{"dir/a": "100644 1"}, After: map[string]string{"dir/a": "100644 2", "b": "100644 1"}, Now: map[string]string{"dir/a": "100644 3", "b": "100644 1"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v, %v; want %+v", got, err, want)
	}

	answers := deliveryAnswers(base, landed, middle, tip)
	answers["/branches/main"] = map[string]any{"commit": map[string]any{"sha": landed}}
	if got, err := read(answers); err != nil || !reflect.DeepEqual(got, workflow.BranchReading{Tip: landed, Contains: true, Own: own}) {
		t.Errorf("the delivery is the tip: %+v, %v", got, err)
	}

	here := "/compare/" + landed + "..." + tip
	answers = deliveryAnswers(base, landed, middle, tip)
	answers[here+"?per_page=1"] = map[string]any{"status": "diverged", "base_commit": map[string]any{"sha": landed}, "merge_base_commit": map[string]any{"sha": base}}
	if got, err := read(answers); err != nil || !reflect.DeepEqual(got, workflow.BranchReading{Tip: tip}) {
		t.Errorf("the branch does not have it: %+v, %v", got, err)
	}

	for name, spoil := range map[string]func(map[string]map[string]any){
		"no branch":              func(a map[string]map[string]any) { delete(a, "/branches/main") },
		"no commits of its own":  func(a map[string]map[string]any) { delete(a, "/compare/"+base+"..."+landed+"?per_page=100&page=1") },
		"a page is missing":      func(a map[string]map[string]any) { delete(a, here+"?per_page=100&page=2") },
		"commits are cut short":  func(a map[string]map[string]any) { a[here+"?per_page=100&page=2"]["commits"] = []any{} },
		"a commit comes twice":   func(a map[string]map[string]any) { a[here+"?per_page=100&page=2"] = a[here+"?per_page=100&page=1"] },
		"fewer than there are":   func(a map[string]map[string]any) { a[here+"?per_page=100&page=2"]["total_commits"] = 1 },
		"the tip is not in them": func(a map[string]map[string]any) { a[here+"?per_page=100&page=1"]["total_commits"] = 1 },
		"another common commit": func(a map[string]map[string]any) {
			a[here+"?per_page=100&page=1"]["merge_base_commit"] = map[string]any{"sha": base}
		},
		"a tree is missing":   func(a map[string]map[string]any) { delete(a, "/git/trees/"+tip+"?recursive=1") },
		"a tree is cut short": func(a map[string]map[string]any) { a["/git/trees/"+tip+"?recursive=1"]["truncated"] = true },
		"a tree that may be":  func(a map[string]map[string]any) { delete(a["/git/trees/"+tip+"?recursive=1"], "truncated") },
		"a tree with nothing": func(a map[string]map[string]any) { a["/git/trees/"+tip+"?recursive=1"]["tree"] = []any{} },
	} {
		answers := deliveryAnswers(base, landed, middle, tip)
		spoil(answers)
		if got, err := read(answers); err == nil || !reflect.DeepEqual(got, workflow.BranchReading{}) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// TestLiveCommit: a server set up for releases reads its own version for a run that finishes, and only
// while its database answers. It knows of no other health.
func TestLiveCommit(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	reads := g.wf.Delivery
	if reads.Live == nil || reads.CI == nil || reads.Branch == nil {
		t.Fatal("a server with releases cannot read what became of one")
	}
	if got, err := reads.Live(t.Context(), "intelligence:healthz"); err != nil || got != "v" {
		t.Errorf("it runs %q, %v", got, err)
	}
	if got, err := reads.Live(t.Context(), "app"); err == nil {
		t.Errorf("the health of something else is %q", got)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := reads.Live(gone, "intelligence:healthz"); err == nil {
		t.Errorf("with no answer of the database it is %q", got)
	}
	if got, err := reads.Branch(t.Context(), queueRepo, "main", g.base, g.base); err == nil {
		t.Errorf("a range of nothing is %+v", got)
	}
}
