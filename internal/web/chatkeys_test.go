package web

import (
	"testing"
)

// The chat box's keys, in Bun with happy-dom (ts/transcript_chat.test.ts). Skipped where there is no Bun.
func TestChatKeysSendOnceAtATime(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/transcript_chat.test.ts", "")
}
