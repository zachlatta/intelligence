package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmMarkdownFileLinks(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_markdown.test.ts", "file:// links")
}

func TestGrimmReadFileAPIAndSQLPolling(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	id, stream := readySession(t, h)
	rep := wfReport()
	rep.Paseo.Workspaces[0].Directory = "/w/worktrees/grimm-1"
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	wtFile := "/w/worktrees/grimm-1/work/brief.md"
	apiURL := "/api/grimm/sessions/" + id + "/read-file"
	body, _ := json.Marshal(map[string]string{"path": wtFile})

	// 1. No GET read/write routes exist (API-first: writes are POST, reads are /api/sql)
	if rec := get(t, h, "/grimm/"+id+"/file?path="+wtFile, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /grimm/{id}/file: %d, want 404", rec.Code)
	}
	if rec := call(t, h, "GET", "/api/grimm/sessions/"+id+"/file?path="+wtFile, "", sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/grimm/sessions/{id}/file: %d, want 404", rec.Code)
	}

	// 2. Unauthenticated refused
	if rec := call(t, anon(h), "POST", apiURL, string(body), sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon POST read-file: %d %s", rec.Code, rec.Body)
	}

	// 3. Cross-site refused
	if rec := call(t, h, "POST", apiURL, string(body), map[string]string{"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST read-file: %d %s", rec.Code, rec.Body)
	}

	// 4. Path outside workspace/repo refused with 403 before queuing
	if rec := call(t, h, "POST", apiURL, `{"path":"/etc/passwd"}`, sameOriginFetch); rec.Code != http.StatusForbidden {
		t.Fatalf("outside path: %d %s", rec.Code, rec.Body)
	}

	// 5. Path traversal refused with 400
	if rec := call(t, h, "POST", apiURL, `{"path":"/w/worktrees/grimm-1/../../etc/passwd"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal path: %d %s", rec.Code, rec.Body)
	}

	// 6. Unknown session refused with 404
	if rec := call(t, h, "POST", "/api/grimm/sessions/00000000-0000-4000-8000-000000000009/read-file", string(body), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown session: %d %s", rec.Code, rec.Body)
	}

	// 7. Valid POST enqueues read_file command and returns 202 {commandId, path, name};
	//    browser reads the result from commands via /api/sql.
	rec := call(t, h, "POST", apiURL, string(body), sameOriginFetch)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid POST read-file: %d %s", rec.Code, rec.Body)
	}
	var queued struct {
		CommandID string `json:"commandId"`
		Path      string `json:"path"`
		Name      string `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	if queued.CommandID == "" || queued.Path != wtFile || queued.Name != "brief.md" {
		t.Fatalf("queued = %+v", queued)
	}

	c := stream.command()
	if c.ID != queued.CommandID || c.Kind != hostclient.ReadFileKind {
		t.Fatalf("host command = %s %s, want %s %s", c.ID, c.Kind, queued.CommandID, hostclient.ReadFileKind)
	}
	var a hostclient.ReadFileArgs
	_ = json.Unmarshal(c.Args, &a)
	if a.Path != wtFile {
		t.Fatalf("command path = %q, want %q", a.Path, wtFile)
	}
	resJSON, _ := json.Marshal(hostclient.CommandResult{
		Content:   "# Brief\n\nAll good.",
		Encoding:  "utf-8",
		MediaType: "text/markdown; charset=utf-8",
		Size:      18,
	})
	succeed(t, stream, c, string(resJSON))

	// Read result through /api/sql exactly as grimm.js does.
	qBody, _ := json.Marshal(map[string]string{
		"query": "SELECT status, result, error FROM commands WHERE id = '" + queued.CommandID + "'",
	})
	code, sqlRes := sqlPost(t, h, string(qBody))
	if code != http.StatusOK || len(sqlRes.Rows) != 1 {
		t.Fatalf("/api/sql commands read: %d %+v", code, sqlRes)
	}
	if sqlRes.Rows[0][0] != "succeeded" {
		t.Fatalf("command status = %v, want succeeded", sqlRes.Rows[0][0])
	}
	gotResult, _ := json.Marshal(sqlRes.Rows[0][1])
	if !strings.Contains(string(gotResult), "# Brief\\n\\nAll good.") {
		t.Fatalf("command result = %s", gotResult)
	}
}
