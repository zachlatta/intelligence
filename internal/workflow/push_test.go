package workflow

import (
	"strings"
	"testing"
)

func TestRunPushBuildersProducePlainTextTitlesAndBodies(t *testing.T) {
	t.Parallel()
	label := "Fix **deploy** for `service` see https://example.com/org/repo/pull/42"
	md := "**Blocked** on `deploy`, see [logs](https://example.com/org/repo/actions/runs/123456789/job/987) and https://docs.example.com/team/runbook/step-4"

	cases := map[string]pendingPush{
		"ask":        askPush(1, "run-1", label, md),
		"fail":       failPush(1, "run-1", label, md),
		"nothingRan": nothingRanPush(1, "run-1", label, md),
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			for _, field := range []string{p.msg.Title, p.msg.Body} {
				if strings.ContainsAny(field, "`*") || strings.Contains(field, "https://") || strings.Contains(field, "](http") {
					t.Errorf("%s notice is not plain text: title=%q body=%q", name, p.msg.Title, p.msg.Body)
				}
			}
			if !strings.Contains(p.msg.Title, "Fix deploy for service") {
				t.Errorf("%s title=%q missing cleaned label", name, p.msg.Title)
			}
		})
	}
}
