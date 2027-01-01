package hostsweb

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

// mayGoBack runs the query docs/architecture.md gives for going back to a server from before handovers, as
// written there and as the read-only role.
func (r *handoverRig) mayGoBack() (answer string, leaving, handovers, devboxes float64) {
	r.t.Helper()
	doc, err := os.ReadFile("../../../docs/architecture.md")
	if err != nil {
		r.t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(doc), "**Going back to a server from before this.**")
	if ok {
		_, text, ok = strings.Cut(text, "```sql\n")
	}
	query, _, end := strings.Cut(text, ";\n```")
	if !ok || !end {
		r.t.Fatal("docs/architecture.md does not give the query")
	}
	code, res := sqlPost(r.t, r.h, q(query))
	if code != http.StatusOK || len(res.Rows) != 1 || len(res.Rows[0]) != 4 {
		r.t.Fatalf("the query answers %d %+v", code, res)
	}
	row := res.Rows[0]
	return row[0].(string), row[1].(float64), row[2].(float64), row[3].(float64)
}

// Going back is allowed only with no run leaving a devbox, no saved work uncollected and no devbox
// with V1 runs about to end: each of the three alone says no, and none of them says yes.
func TestGoingBackWaitsForWorkOnItsWayHome(t *testing.T) {
	t.Parallel()
	mark := func(barred string) string { return `UPDATE workflow_runs SET burst_barred = '` + barred + `'` }
	handover := func(stored, collected, dropped string) string {
		return `INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, started_at, stored_at, collected_at, dropped_at)
			SELECT account_id, id, host, branch, repeat('1', 40), now(), ` + stored + `, ` + collected + `, ` + dropped + ` FROM workflow_runs`
	}
	const draining = `UPDATE devbox_instances SET state = 'draining'`
	const older = `; UPDATE hosts SET features = array_remove(features, 'run_handovers') WHERE ephemeral`
	for name, c := range map[string]struct {
		state                        string
		leaving, handovers, devboxes float64 // what the query counts; all 0 says yes
	}{
		"a run at work":                      {state: `SELECT 1`},
		"a run missing a login":              {state: mark("returned"), leaving: 1},
		"a run going home to land":           {state: mark("landing"), leaving: 1},
		"a schedule's run going home":        {state: mark("scheduled_landing"), leaving: 1},
		"a run waiting for an older box":     {state: mark("returned") + older, leaving: 1},
		"a landing waiting for an older box": {state: mark("landing") + older, leaving: 1},
		"a run that got home":                {state: mark("landing") + `, host = '` + moveHome + `'`},
		"a run marked on a box that is gone": {state: mark("returned") + `; UPDATE devbox_instances SET state = 'deleted'; UPDATE hosts SET archived_at = now() WHERE ephemeral`},
		"a schedule's run at work":           {state: mark("scheduled")},

		"saved work":     {state: handover("now()", "NULL", "NULL"), handovers: 1},
		"an upload":      {state: handover("NULL", "NULL", "NULL"), handovers: 1},
		"collected work": {state: handover("now()", "now()", "NULL")},
		"expired work":   {state: handover("now()", "NULL", "now()")},

		"a draining box":                    {state: draining, devboxes: 1},
		"a host marked draining":            {state: `UPDATE hosts SET lifecycle = 'draining' WHERE ephemeral`, devboxes: 1},
		"a box near its hard end":           {state: `UPDATE devbox_instances SET hard_expires_at = now() + interval '75 minutes'`, devboxes: 1},
		"a box near its last upload":        {state: `UPDATE devbox_instances SET hard_expires_at = now() + interval '90 minutes', final_upload_lead_min = 15`, devboxes: 1},
		"a box hours from its hard end":     {state: `UPDATE devbox_instances SET hard_expires_at = now() + interval '90 minutes'`},
		"a box near its spend cap":          {state: `UPDATE devbox_instances SET accrued_usd = spend_cap_usd - hourly_usd`, devboxes: 1},
		"a box whose price stops below it":  {state: `UPDATE devbox_instances SET accrued_usd = spend_cap_usd - hourly_usd, monthly_usd = spend_cap_usd - 0.01`},
		"a draining box, its client older":  {state: draining + older},
		"a draining box without a run":      {state: draining + `; UPDATE workflow_runs SET status = 'canceled'`},
		"a draining box with only a V2 run": {state: draining + `; UPDATE workflow_runs SET runtime = 'container'`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newHandoverRig(t)
			for s := range strings.SplitSeq(c.state, "; ") {
				r.exec(s)
			}
			want := "yes"
			if c.leaving+c.handovers+c.devboxes > 0 {
				want = "no"
			}
			answer, leaving, handovers, devboxes := r.mayGoBack()
			if answer != want || leaving != c.leaving || handovers != c.handovers || devboxes != c.devboxes {
				t.Errorf("may go back: %s (%v leaving, %v handovers, %v devboxes), want %s (%v, %v, %v)",
					answer, leaving, handovers, devboxes, want, c.leaving, c.handovers, c.devboxes)
			}
		})
	}
}
