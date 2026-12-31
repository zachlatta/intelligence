package workflowsweb

import "testing"

// The top bar says how many entries are unseen in words, not only with a mark: the tab's
// accessible name carries the count, and the mark is the count itself.
func TestWhatsNewScriptBehaviour(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/whatsnew.test.ts", "")
}
