package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// On 2026-12-12, 13 runs on one repository asked Zach within 90 minutes, 11 of them blocked only by
// the repository's deploy claim, held by one run that was itself waiting on him: 13 asks for one
// decision. An ask that names a claim held by another live run of the repository that is waiting on
// Zach is refused: the asking run waits on that run, which the land notice or the claim's release
// resumes. A different question for Zach still goes through.
func TestAskNamingAWaitingClaimHolderIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	holder := startRun(t, h, wf, "Ship the billing page")
	succeed(t, host, host.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	asker := startRun(t, h, wf, "Ship the help page")
	succeed(t, host, host.command(), `{"workspaceId":"w-b","agentId":"orch-b"}`)

	if code, msg := move(t, h, key, holder, map[string]string{"move": "claim", "deliverable": "x-deploy"}); code != http.StatusOK {
		t.Fatalf("claim = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, holder, map[string]string{"move": "ask", "note": "Deploy the billing page now?"}); code != http.StatusOK {
		t.Fatalf("holder's ask = %d %s", code, msg)
	}

	for name, m := range map[string]map[string]string{
		"full id and deliverable": {"move": "ask", "note": "Blocked: run " + holder + " holds x-deploy and waits on you. Land anyway?"},
		"8-char prefix":           {"move": "ask", "note": "Run " + holder[:8] + " is waiting on you; should I wait?"},
		"deliverable only":        {"move": "ask", "note": "The X-Deploy claim is held. Wait or skip?"},
		"named in why":            {"move": "ask", "note": "Can I land?", "blockedBy": "other", "why": "x-deploy is claimed by another run"},
	} {
		code, msg := move(t, h, key, asker, m)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: ask = %d %s, want 400", name, code, msg)
		}
		for _, want := range []string{holder, "x-deploy", "status --run " + asker, "--waiting-on " + holder, "land", "--blocked-by", "--why"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: refusal %q lacks %q", name, msg, want)
			}
		}
	}
	if r := readRun(t, h, asker); r["status"] != workflow.Running || r["note"] != "" {
		t.Fatalf("a refused ask paused the run: %v", r)
	}
	if code, res := sqlPost(t, h, q(`SELECT id FROM workflow_run_events WHERE kind='ask' AND run_id=`+sqlString(asker))); code != http.StatusOK || len(res.Rows) != 0 {
		t.Fatalf("refused asks recorded ask events: %d %+v", code, res)
	}

	// A different question for Zach still goes through.
	if code, msg := move(t, h, key, asker, map[string]string{"move": "ask", "note": "Spend $40 on a larger restore volume?", "blockedBy": "money"}); code != http.StatusOK {
		t.Fatalf("ask --blocked-by money = %d %s", code, msg)
	}
	if r := readRun(t, h, asker); r["status"] != workflow.Waiting {
		t.Fatalf("money ask did not wait: %v", r)
	}
}

// Once the claim holder is no longer waiting on Zach, naming its claim does not refuse an ask.
func TestAskNamingARunningClaimHolderGoesThrough(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	holder := startRun(t, h, wf, "Ship the billing page")
	succeed(t, host, host.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	asker := startRun(t, h, wf, "Ship the help page")
	succeed(t, host, host.command(), `{"workspaceId":"w-b","agentId":"orch-b"}`)
	if code, msg := move(t, h, key, holder, map[string]string{"move": "claim", "deliverable": "x-deploy"}); code != http.StatusOK {
		t.Fatalf("claim = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, asker, map[string]string{"move": "ask", "note": "Run " + holder + " holds x-deploy; is that expected?"}); code != http.StatusOK {
		t.Fatalf("ask naming a running holder = %d %s", code, msg)
	}
}
