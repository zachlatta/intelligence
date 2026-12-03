package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// When the Android app is connected it suppresses the browser's push on the phone and shows its own
// notice from the notification stream, so a run that failed before any agent started must carry its
// Retry action there too: in notification_events (readable with read-only SQL) and in the SSE payload.
func TestANothingRanNoticeCarriesRetryToTheAndroidStream(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	run := startRun(t, h, fixedWorkflow(t, h), "Draft the onboarding checklist")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET start_retries = $2 WHERE id = $1`, run, workflow.StartRetryLimit); err != nil {
		t.Fatal(err)
	}
	failCommand(t, host, host.command(), "workspace.create.request: paseo connection closed")
	if got := runField(t, h, run, "status"); got != "failed" {
		t.Fatalf("status = %v, want failed", got)
	}

	retryURL := "/api/workflow-runs/" + run + "/retry"
	code, res := sqlPost(t, h, q(`SELECT title, actions->0->>'action', actions->0->>'title', actions->0->>'url'
		FROM notification_events WHERE kind = 'workflow_failed' AND conversation_id = `+sqlString("workflow-"+run)))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("notification_events = %d %+v, want one workflow_failed row", code, res)
	}
	if row := res.Rows[0]; !strings.HasPrefix(row[0].(string), "Nothing ran") || row[1] != "retry" || row[2] != "Retry" || row[3] != retryURL {
		t.Fatalf("notification event = %+v, want Nothing ran with a Retry action to %s", row, retryURL)
	}

	// The stream sends it, actions and all, on replay from the start.
	srv := serve(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/notifications/stream?clientId=pixel-1&platform=android", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(h.(*testServer).cookie)
	req.Header.Set("Last-Event-ID", "0")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if f := readSSEEvent(t, br, 5*time.Second); f.Event != "connected" {
		t.Fatalf("first event = %+v", f)
	}
	for {
		f := readSSEEvent(t, br, 5*time.Second)
		var ev webpush.NotificationEvent
		if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
			t.Fatalf("unmarshal %q: %v", f.Data, err)
		}
		if ev.Kind != "workflow_failed" {
			continue
		}
		if len(ev.Actions) != 1 || ev.Actions[0] != (webpush.Action{Action: "retry", Title: "Retry", URL: retryURL}) {
			t.Fatalf("streamed actions = %+v, want one Retry action to %s", ev.Actions, retryURL)
		}
		return
	}
}
