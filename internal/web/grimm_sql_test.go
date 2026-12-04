package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/grimm"
)

// Grimm's agents read Intelligence with `intelligence grimm sql|schema|describe`: one read-only
// query through the agent route with the host's key, run as the host's account's read-only role,
// the same as /api/sql and the MCP query tool. Writes fail, another account's rows are invisible,
// and only an agent of an active Grimm session on that host may ask.
func TestGrimmAgentsReadIntelligenceWithReadOnlyAccountScopedSQL(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	ensureChanges(h)
	session, _ := readySession(t, h)
	ctx := t.Context()
	_, otherKey, otherRun := otherAccount(t, h, d)
	key := keyOf(t, h, "host-1")
	agent := func(key, id string, c grimm.Call) (int, string) {
		t.Helper()
		b, _ := json.Marshal(c)
		rec := call(t, anon(h), http.MethodPost, grimm.AgentPath, string(b), map[string]string{"Authorization": "Bearer " + key, grimm.AgentHeader: id})
		var out struct{ Message string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Message == "" {
			out.Message = rec.Body.String()
		}
		return rec.Code, out.Message
	}

	// The manager and a worker both read the session's state.
	for _, id := range []string{"mgr-ready", "w-1"} {
		code, out := agent(key, id, grimm.Call{Verb: "sql", Text: "SELECT name, role FROM grimm_workers WHERE session_id = '" + session + "'"})
		if code != http.StatusOK || out != "name\trole\nathena\tbuilder\n(1 row)" {
			t.Fatalf("%s sql = %d %q", id, code, out)
		}
	}

	// --json gives the columns, rows and counts as /api/sql does.
	code, out := agent(key, "w-1", grimm.Call{Verb: "sql", Text: "SELECT generate_series(1, 5) AS n", Lines: 2, Format: "json"})
	var res struct {
		Columns   []struct{ Name, Type string }
		Rows      [][]any
		RowCount  int
		Truncated bool
	}
	if code != http.StatusOK || json.Unmarshal([]byte(out), &res) != nil || res.RowCount != 2 || !res.Truncated || len(res.Columns) != 1 || res.Columns[0].Name != "n" {
		t.Fatalf("json sql = %d %q (%+v)", code, out, res)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "sql", Text: "SELECT generate_series(1, 5)", Lines: 3}); code != http.StatusOK || !strings.Contains(out, "truncated at --limit 3") {
		t.Fatalf("limit = %d %q", code, out)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "sql", Text: "SELECT 1", Lines: 10001}); code != http.StatusBadRequest || !strings.Contains(out, "limit") {
		t.Fatalf("limit over the cap = %d %q", code, out)
	}

	// Schema and describe are the MCP tools' queries.
	if code, out := agent(key, "w-1", grimm.Call{Verb: "schema"}); code != http.StatusOK || !strings.Contains(out, "grimm_sessions\t") || !strings.Contains(out, "workflow_runs\t") {
		t.Fatalf("schema = %d %q", code, out)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "describe", Args: []string{"grimm_workers"}}); code != http.StatusOK || !strings.Contains(out, "\nname\t") || !strings.Contains(out, "\nsession_id\t") {
		t.Fatalf("describe = %d %q", code, out)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "describe", Args: []string{"no_such_relation"}}); code != http.StatusOK || !strings.Contains(out, "(0 rows)") {
		t.Fatalf("describe unknown = %d %q", code, out)
	}

	// Every write is refused, whatever its shape, and changes nothing.
	for _, q := range []string{
		"DELETE FROM grimm_workers",
		"UPDATE grimm_workers SET name = 'pwned'",
		"INSERT INTO grimm_directives (session_id, seq, text) VALUES ('" + session + "', 99, 'x')",
		"CREATE TABLE grimm_pwned (x int)",
		"SELECT 1; DELETE FROM grimm_workers",
		"WITH gone AS (DELETE FROM grimm_workers RETURNING 1) SELECT * FROM gone",
		"SET TRANSACTION READ WRITE; DELETE FROM grimm_workers",
		"SET LOCAL ROLE NONE; DELETE FROM grimm_workers",
	} {
		code, out := agent(key, "mgr-ready", grimm.Call{Verb: "sql", Text: q})
		if code == http.StatusOK {
			t.Errorf("write %q = %d %q, want refused", q, code, out)
		}
	}
	var name string
	if err := d.Owner.QueryRow(ctx, `SELECT name FROM grimm_workers WHERE session_id = $1`, session).Scan(&name); err != nil || name != "athena" {
		t.Fatalf("after refused writes: %q %v", name, err)
	}
	var pwned bool
	if err := d.Owner.QueryRow(ctx, `SELECT to_regclass('public.grimm_pwned') IS NOT NULL`).Scan(&pwned); err != nil || pwned {
		t.Fatalf("a table was created: %v %v", pwned, err)
	}

	// The query runs as the account's read-only role: another account's run is invisible.
	if code, out := agent(key, "w-1", grimm.Call{Verb: "sql", Text: "SELECT count(*) FROM workflow_runs WHERE id = '" + otherRun + "'"}); code != http.StatusOK || !strings.Contains(out, "count\n0\n") {
		t.Fatalf("other account's run = %d %q", code, out)
	}
	var owner int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_runs WHERE id = $1`, otherRun).Scan(&owner); err != nil || owner != 1 {
		t.Fatalf("the other run exists for the owner: %d %v", owner, err)
	}
	var ownerRole string
	if err := d.Owner.QueryRow(ctx, `SELECT current_user`).Scan(&ownerRole); err != nil {
		t.Fatal(err)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "sql", Text: "SELECT current_user = '" + ownerRole + "' AS is_owner, current_setting('transaction_read_only') AS ro"}); code != http.StatusOK || out != "is_owner\tro\nfalse\ton\n(1 row)" {
		t.Fatalf("role = %d %q", code, out)
	}

	// Only an agent of an active Grimm session on the key's host and account may ask.
	if code, out := agent(key, "stranger", grimm.Call{Verb: "sql", Text: "SELECT 1"}); code != http.StatusForbidden {
		t.Fatalf("unknown agent = %d %q", code, out)
	}
	if code, out := agent(key, "", grimm.Call{Verb: "schema"}); code != http.StatusForbidden {
		t.Fatalf("no agent = %d %q", code, out)
	}
	if code, out := agent(otherKey, "mgr-ready", grimm.Call{Verb: "sql", Text: "SELECT 1"}); code != http.StatusForbidden {
		t.Fatalf("another account's host naming this session's agent = %d %q", code, out)
	}
	if code, out := agent("not-a-key", "mgr-ready", grimm.Call{Verb: "sql", Text: "SELECT 1"}); code != http.StatusUnauthorized {
		t.Fatalf("bad key = %d %q", code, out)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "sql", Text: "  "}); code != http.StatusBadRequest {
		t.Fatalf("empty query = %d %q", code, out)
	}
	if code, out := agent(key, "w-1", grimm.Call{Verb: "describe"}); code != http.StatusBadRequest {
		t.Fatalf("describe without a table = %d %q", code, out)
	}
}
