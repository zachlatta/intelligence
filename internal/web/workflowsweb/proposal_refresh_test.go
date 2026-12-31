package workflowsweb

import "testing"

func TestProposalRepliesRefreshWithoutLosingDraft(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/proposals.test.ts", "")
}
