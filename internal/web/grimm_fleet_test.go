package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestGrimmUpdateSubjectsView: grimm_update_subjects names the worker or run behind each line of a
// thread update row, from the wakeups that row carried, so the phone's Fleet tab can file the
// update under that worker or run instead of in the chat. Dropped wakeups are left out, and the
// view reads only the account's own rows.
func TestGrimmUpdateSubjectsView(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	stream := grimmRig(t, h)

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)

	var msgID int64
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body, data)
		SELECT id, account_id, 'thread', 'intelligence', 'update', '[Grimm update] news', '{"summaries":["nova finished","run advanced"]}'
		FROM grimm_sessions WHERE id = $1 RETURNING id`, created.ID).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	runID := "11111111-2222-4333-8444-555555555555"
	for _, w := range []struct {
		worker, foldKey, summary string
		dropped                  bool
	}{
		{"nova", "", "nova finished its turn", false},
		{"", "run:" + runID, "Factory Task moved to step 3", false},
		{"", "grimm_update:abc", "Grimm was updated", false},
		{"orion", "", "orion was archived", true},
	} {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, fold_key, delivered_at, dropped, message_id)
			SELECT id, account_id, $2, $3, $3, $4, now(), $5, $6 FROM grimm_sessions WHERE id = $1`,
			created.ID, w.worker, w.summary, w.foldKey, w.dropped, msgID); err != nil {
			t.Fatal(err)
		}
	}

	rows := sqlQuery(t, h, `SELECT to_jsonb(u) FROM grimm_update_subjects u WHERE session_id = '`+created.ID+`' ORDER BY wakeup_id`)
	type subject struct {
		ItemID  string  `json:"item_id"`
		Worker  *string `json:"worker"`
		RunID   *string `json:"run_id"`
		Summary string  `json:"summary"`
		At      string  `json:"at"`
	}
	var got []subject
	for _, r := range rows {
		var s subject
		if err := json.Unmarshal(r[0], &s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if len(got) != 3 {
		t.Fatalf("subjects = %+v, want 3 (the dropped wakeup left out)", got)
	}
	wantItem := "m" + jsonNumber(msgID)
	for _, s := range got {
		if s.ItemID != wantItem || s.At == "" {
			t.Errorf("subject %+v: want item_id %s and a time", s, wantItem)
		}
	}
	if got[0].Worker == nil || *got[0].Worker != "nova" || got[0].RunID != nil || got[0].Summary != "nova finished its turn" {
		t.Errorf("worker subject = %+v", got[0])
	}
	if got[1].Worker != nil || got[1].RunID == nil || *got[1].RunID != runID {
		t.Errorf("run subject = %+v", got[1])
	}
	if got[2].Worker != nil || got[2].RunID != nil || got[2].Summary != "Grimm was updated" {
		t.Errorf("session subject = %+v, want neither worker nor run", got[2])
	}

	headers, _, _ := otherAccount(t, h, d)
	b, _ := json.Marshal(map[string]string{"query": `SELECT count(*) FROM grimm_update_subjects`})
	other := call(t, h, "POST", "/api/sql", string(b), headers)
	if other.Code != http.StatusOK || !strings.Contains(other.Body.String(), `[[0]]`) {
		t.Fatalf("other account reads %d %s, want no rows", other.Code, other.Body)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// TestGrimmPhoneTabsAndFleetMarkup: on a phone the page has three tabs (Needs you, Fleet, Chat),
// a Fleet panel with its host and quota strips, and a Needs you empty state; desktop keeps its
// columns (Team, Workflows, Updates) as they were.
func TestGrimmPhoneTabsAndFleetMarkup(t *testing.T) {
	t.Parallel()
	html := readWebFile(t, "grimm.html")
	css := readWebFile(t, "grimm.css")
	tabs := html[strings.Index(html, `id="g-tabs"`):]
	tabs = tabs[:strings.Index(tabs, "</nav>")]
	order := []string{`data-tab="needs"`, `data-tab="fleet"`, `data-tab="chat"`}
	last := -1
	for _, want := range order {
		i := strings.Index(tabs, want)
		if i < 0 || i < last {
			t.Fatalf("tabs %q: want %v in that order", tabs, order)
		}
		last = i
	}
	if strings.Contains(tabs, `data-tab="team"`) {
		t.Errorf("phone tabs still have Team: %q", tabs)
	}
	for _, want := range []string{`id="g-fleet"`, `id="g-fleet-hosts"`, `id="g-fleet-quota"`, `id="g-fleet-list"`, `id="g-needs-empty"`, `id="g-needs-count"`, `id="g-fleet-count"`,
		`id="g-roster"`, `id="g-workflows-panel"`, `id="g-bus"`} {
		if !strings.Contains(html, want) {
			t.Errorf("grimm.html missing %s", want)
		}
	}
	for _, want := range []string{`.grimm[data-tab="fleet"] .g-fleet`, `.grimm[data-tab="needs"]`, `.g-col.g-fleet { display: none; }`} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css missing %q", want)
		}
	}
}

// TestGrimmFleetAndModulesBunSuite runs the page tests for the split Grimm modules: keyed Fleet and
// roster rendering, the phone chat filter, tabs that keep their scroll position, and the layout
// grimm.css gives each width and tab (Fleet only on the phone's Fleet tab).
func TestGrimmFleetAndModulesBunSuite(t *testing.T) {
	t.Parallel()
	for _, f := range []string{"ts/grimm/fleet.test.ts", "ts/grimm/keyed.test.ts", "ts/grimm/page.test.ts", "ts/grimm/layout.test.ts"} {
		runBunTest(t, f, "")
	}
}
