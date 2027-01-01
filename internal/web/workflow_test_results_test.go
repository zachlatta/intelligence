package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestV2TestResults(t *testing.T) {
	t.Parallel()
	g, runs := landRigWith(t, 1, "checks:\n  - {name: preflight, run: 'true', public: true}\n")
	r := runs[0]
	ctx := t.Context()
	sock := filepath.Join(g.state, strings.ReplaceAll(r.id, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	defer c.CloseIdleConnections()
	post := func(id, extra string, want int) {
		t.Helper()
		resp, err := c.Post("http://agent/api/workflow-runs/"+r.id+"/test-attempts", "application/json", strings.NewReader(`{"attempt":"`+id+`"`+extra+`}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
	}
	const a, b, d = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	outcome := func(result string) string {
		return `,"report":{"state":"complete","tests":[{"key":"` + strings.Repeat("a", 64) + `","result":"` + result + `"}]}`
	}
	post(a, outcome("pass"), 409)
	post(a, "", 200)
	post(b, "", 200)
	post(d, "", 200)
	post(a, strings.Replace(outcome("pass"), strings.Repeat("a", 64), "secret-value", 1), 400)
	post(a, outcome("fail"), 200)
	post(a, outcome("fail"), 200)
	post(a, outcome("pass"), 409)
	post(a, "", 409)
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_test_attempts SET generation=generation+1 WHERE run_id=$1 AND attempt=$2`, r.id, d); err != nil {
		t.Fatal(err)
	}
	post(d, outcome("pass"), 409)
	post(d, `,"exit":"secret-value","report":{"state":"missing"}`, 400)
	r.commit(t, "change", map[string]string{"addition": "ok"})
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built"}`); code != 200 {
		t.Fatal(code, msg)
	}
	post(b, outcome("pass"), 200)
	g.deliver()
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != 200 {
		t.Fatal(code, msg)
	}
	g.deliverUntil("land", func() bool { return g.landStatuses()["landed"] == 1 })
	for host, want := range map[string]string{"host-a": "agent:0:fail,agent:0:pass,agent:0:missing,land:1:missing,land:1:skipped", "other-reader": ""} {
		reader := dbtest.Reader(t, g.d, host)
		var got string
		err := reader.QueryRow(ctx, `SELECT coalesce(string_agg(source||':'||step||':'||coalesce(t->>'result',c.v->>'state','missing'),',' ORDER BY step,attempt,c.n),'')
 FROM workflow_test_attempts LEFT JOIN LATERAL jsonb_array_elements(checks) WITH ORDINALITY c(v,n) ON true LEFT JOIN LATERAL jsonb_array_elements(c.v->'tests') t ON true
 WHERE run_id=$1 AND step BETWEEN 0 AND 1`, r.id).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("%s: %q, %v", host, got, err)
		}
		var count int
		if err := reader.QueryRow(ctx, "SELECT count(*) FROM workflow_test_attempts WHERE run_id=$1", r.id).Scan(&count); err != nil || host == "other-reader" && count != 0 {
			t.Fatal(count, err)
		}
	}
}
