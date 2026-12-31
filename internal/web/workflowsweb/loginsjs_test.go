package workflowsweb

import "testing"

func TestLoginsScriptWarnsAndFixes(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/logins.test.ts", "")
}
