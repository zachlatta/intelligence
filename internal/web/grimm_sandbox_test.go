package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

func TestGrimmSandboxUIAndAPI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	d := h.(*testServer).d

	// Before the host reports Docker sandbox support, creating a sandboxed session returns 409.
	res := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","sandbox":true}`, sameOriginFetch)
	if res.Code != http.StatusConflict {
		t.Fatalf("POST sandbox session without docker = %d %s, want 409", res.Code, res.Body.String())
	}

	// Host reports Docker sandbox capability.
	rep := wfReport()
	rep.Sandbox = &sandbox.Capability{
		Available:    true,
		Runtime:      "docker",
		DefaultImage: "intelligence-sandbox:latest",
		Providers:    []string{"claude"},
	}
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// New-session page renders host sandbox capability attributes and form controls.
	page := get(t, h, "/?new=1", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /?new=1 = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		`id="g-new-sandbox"`,
		`id="g-new-sandbox-image"`,
		`data-sandbox="1"`,
		`data-sandbox-image="intelligence-sandbox:latest"`,
		// The host label says the sandbox is an option, not that every session runs in Docker.
		`>host-1 (Docker sandbox available)</option>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /?new=1 missing %q", want)
		}
	}
	if strings.Contains(body, " (Docker)</option>") {
		t.Errorf("GET /?new=1 still labels a host %q", "(Docker)")
	}

	// Create a sandboxed session via API.
	res = call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"Container Demo","sandbox":true}`, sameOriginFetch)
	if res.Code != http.StatusCreated {
		t.Fatalf("POST sandbox session = %d %s, want 201", res.Code, res.Body.String())
	}
	var created struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// Session page renders the visible Sandbox badge and end-session container cleanup note.
	sp := get(t, h, created.URL, nil)
	if sp.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", created.URL, sp.Code)
	}
	sbody := sp.Body.String()
	if !strings.Contains(sbody, `id="g-sandbox"`) || strings.Contains(sbody, `id="g-sandbox" data-status="pending" hidden`) {
		t.Errorf("session page should visibly render #g-sandbox badge")
	}
	if !strings.Contains(sbody, `id="g-end-sandbox-note"`) {
		t.Errorf("session page should include #g-end-sandbox-note in end dialog")
	}

	// Simulate sandbox running, then verify SQL visibility and end-session cleanup.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE grimm_sessions SET workspace_id = 'ws-1', container_status = 'running', container_id = 'cid-demo1234' WHERE id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}

	sqlRes := call(t, h, "POST", "/api/sql", `{"query":"SELECT container, container_status, container_id, container_image FROM grimm_session_status WHERE id = '`+created.ID+`'"}`, sameOriginFetch)
	if sqlRes.Code != http.StatusOK {
		t.Fatalf("POST /api/sql = %d %s", sqlRes.Code, sqlRes.Body.String())
	}
	if !strings.Contains(sqlRes.Body.String(), `"cid-demo1234"`) || !strings.Contains(sqlRes.Body.String(), `"running"`) {
		t.Fatalf("unexpected /api/sql response: %s", sqlRes.Body.String())
	}

	arch := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/archive", `{"deleteWorktree":false}`, sameOriginFetch)
	if arch.Code != http.StatusOK {
		t.Fatalf("POST archive = %d %s", arch.Code, arch.Body.String())
	}
	var rmCount int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM commands WHERE host = 'host-1' AND kind = 'sandbox_remove'`).Scan(&rmCount); err != nil {
		t.Fatal(err)
	}
	if rmCount != 1 {
		t.Fatalf("expected 1 sandbox_remove command, got %d", rmCount)
	}
}
