package hostsweb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The pages that list the fleet do not count its transcript entries, which they do not show: they
// load while that table is locked. GET /api/hosts gives the counts.
func TestFleetPagesDoNotReadTranscriptEntries(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now()
	h := newServer(t, d, d.Owner, "c0ffee", func(c *Config) { c.Now = func() time.Time { return now } })
	sendReport(t, h, sampleReport)
	sendBatch(t, h, batch(true, "ep1", tentry(1, `{"type":"user_message","text":"hello"}`)))
	// The batch's stream took over from the report's and has closed. The pages say the host is offline
	// from when the server has seen that, a moment later.
	eventually(t, "the host to be offline", func() bool {
		return countRows(t, d, `SELECT count(*) FROM host_status WHERE name = 'host-1' AND NOT online`) == 1
	})
	paths := []string{"/hosts", docsAgentsPath, idlePath, "/resources", "/schedules", "/hosts/host-1/workspaces/new", "/hosts/host-1/workspaces/w-app/agents/new"}
	before := map[string]string{}
	for _, path := range paths {
		before[path] = okPage(t, h, path)
	}
	if api := okPage(t, h, "/api/hosts"); !strings.Contains(api, `"transcriptEntries":1`) {
		t.Errorf("GET /api/hosts does not count the transcript's entry: %s", api)
	}
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), "LOCK TABLE transcript_entries IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		waits, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		req := httptest.NewRequestWithContext(waits, http.MethodGet, path, nil)
		signedIn(h, req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		cancel()
		if rec.Code != http.StatusOK || rec.Body.String() != before[path] {
			t.Errorf("%s with transcript_entries locked: %s", path, pageProblem(rec))
		}
	}
}
