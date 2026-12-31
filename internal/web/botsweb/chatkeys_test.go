package botsweb

import "testing"

// The chat box's keys, exercised under Bun + happy-dom against ts/transcript.ts.
func TestChatKeysSendOnceAtATime(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/transcript.test.ts", "")
}
