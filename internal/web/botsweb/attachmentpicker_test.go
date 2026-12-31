package botsweb

import "testing"

func TestAttachmentPickerBehaviour(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/attachments.test.ts", "")
}
