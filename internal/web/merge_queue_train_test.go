package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestTrainStreamIsolation(t *testing.T) {
	t.Parallel()
	h, db := dbServer(t)
	old := sendReport(t, h, wfReport())
	_ = old.conn.CloseNow()
	var id string
	if err := db.Owner.QueryRow(t.Context(), `INSERT INTO commands(host,kind,args,created_at,expires_at)
		VALUES('host-1','merge_queue_release','{}',now()-interval '1 minute',now()+interval '1 hour') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Owner.Exec(t.Context(), `INSERT INTO commands(host,kind,args,created_at,expires_at)
		VALUES('host-1','archive_agent','{"agentId":"barrier"}',now(),now()+interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	b := openStream(t, h, "host-1")
	if c := b.command(); c.Kind != hostclient.ArchiveAgentKind {
		t.Fatal("unsigned release reached host")
	}
	var failed bool
	if err := db.Owner.QueryRow(t.Context(), "SELECT status='failed' AND result IS NULL AND error='release_unsigned' FROM commands WHERE id=$1", id).Scan(&failed); err != nil || !failed {
		t.Fatal("unsigned release did not fail independently", err)
	}
}

func TestTrainRoutesStayPrivate(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	a := g.h.(*testServer).srv
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/queue/releases/{command}/claim", a.hostWrite(a.claimTrain))
	mux.HandleFunc("POST /api/queue/releases/{command}/bundles/{bundle}", a.hostWrite(a.releaseBundle))
	for _, suffix := range []string{"claim", "bundles/bundle"} {
		for _, h := range []http.Handler{g.h, mux} {
			req := httptest.NewRequest(http.MethodPost, "/api/queue/releases/command/"+suffix, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+keyOf(t, g.h, "host-1"))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Fatalf("%s returned %d", suffix, w.Code)
			}
		}
	}
}
