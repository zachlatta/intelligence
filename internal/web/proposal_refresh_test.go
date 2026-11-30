package web

import "testing"

func TestProposalRepliesRefreshWithoutLosingDraft(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/proposal_thread.test.ts", "")
}
