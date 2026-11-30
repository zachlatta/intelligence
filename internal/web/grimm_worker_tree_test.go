package web

import (
	"strings"
	"testing"
)

// The Team tab renders a worker tree: each worker's live sub-workers in a collapsible .g-subtree
// under its card, the cards still focusable by name, and a sub-worker whose parent is archived
// shown at the top level rather than lost.
func TestGrimmTeamRendersAWorkerTreeJS(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm.test.ts", "worker tree")
	css := readWebFile(t, "grimm.css")
	for _, want := range []string{".g-subtree {", ".g-subtree-toggle {"} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css lacks %s", want)
		}
	}
	js := readWebFile(t, "dist/grimm.js")
	if !strings.Contains(js, "also archives its ${below} sub-worker") {
		t.Error("archiving a parent from the page does not warn that it cascades")
	}
}
