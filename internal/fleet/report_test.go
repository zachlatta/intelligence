package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Observe every row operation, including a delete followed by an identical insert.
func watchReportWrites(t *testing.T, r *Registry) func(string) {
	t.Helper()
	_, err := r.p.Exec(ctx, `
		CREATE TABLE report_writes (op text);
		CREATE FUNCTION log_report_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO report_writes VALUES (TG_OP || ' ' || coalesce(NEW.id, OLD.id));
			RETURN NULL;
		END $$;
		CREATE TRIGGER log_write AFTER INSERT OR UPDATE OR DELETE ON workspaces
			FOR EACH ROW EXECUTE FUNCTION log_report_write();
		CREATE TRIGGER log_write AFTER INSERT OR UPDATE OR DELETE ON agents
			FOR EACH ROW EXECUTE FUNCTION log_report_write();`)
	if err != nil {
		t.Fatal(err)
	}
	return func(want string) {
		t.Helper()
		var got string
		if err := r.p.QueryRow(ctx, `WITH ops AS (DELETE FROM report_writes RETURNING op)
			SELECT coalesce(string_agg(op, ', ' ORDER BY op), '') FROM ops`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("writes = %q, want %q", got, want)
		}
	}
}

func TestReportWritesOnlyChanges(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	rep := full()
	record(t, r, rep, t1)
	check := watchReportWrites(t, r)
	events := changes(t, r.p)
	ch, stop := events.Subscribe(AgentsTopic(rep.Name))
	defer stop()
	events.Ready(t.Context())
	drain(ch)
	record(t, r, rep, t1.Add(time.Second))
	check("")
	woken(t, ch, "repeated report")

	w, a := rep.Paseo.Workspaces, rep.Paseo.Agents
	w[0].Tags = []string{"a,b", "c"}
	record(t, r, rep, t1)
	check("UPDATE w1")
	a[1].UpdatedAt = t1.Add(999 * time.Nanosecond)
	record(t, r, rep, t1)
	check("UPDATE a2")
	a[1].UpdatedAt = t1.In(time.FixedZone("east", 3600))
	w[1].Tags = []string{}
	w[0], w[1] = w[1], w[0]
	a[0], a[1] = a[1], a[0]
	record(t, r, rep, t1)
	check("")

	// Move a3 off w2 before it disappears. Add one of each, drop one
	// of each and change one of each, leaving the other rows alone.
	w[0] = hostclient.Workspace{ID: "w4"}
	w[1].Tags = []string{"c", "a,b"}
	a[0] = hostclient.Agent{ID: "a4", WorkspaceID: "w4"}
	a[2].WorkspaceID = "w4"
	record(t, r, rep, t1)
	check("DELETE a2, DELETE w2, INSERT a4, INSERT w4, UPDATE a3, UPDATE w1")
	record(t, r, rep, t1)
	check("")
}

// A deploy migrates while the server before it still takes reports, and a rollback keeps the schema.
func TestReportToleratesColumnsAddedByALaterServer(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	rep := full()
	record(t, r, rep, t1)
	// These views read whole rows, so a migration has to drop them to add a column.
	if _, err := r.p.Exec(ctx, `DROP VIEW recorded_workspaces, recorded_agents CASCADE;
		ALTER TABLE workspaces ADD COLUMN later text NOT NULL DEFAULT 'kept';
		ALTER TABLE agents ADD COLUMN later text NOT NULL DEFAULT 'kept'`); err != nil {
		t.Fatal(err)
	}
	r.p.Reset() // as after a rollback: connections that never saw the old layout
	check := watchReportWrites(t, r)
	record(t, r, rep, t1)
	check("")
	rep.Paseo.Workspaces[0].Name = "renamed"
	rep.Paseo.Agents[0] = hostclient.Agent{ID: "a4", WorkspaceID: "w4"}
	record(t, r, rep, t1)
	check("DELETE a1, INSERT a4, INSERT w4, UPDATE w1")
	var kept bool
	if err := r.p.QueryRow(ctx, `SELECT (SELECT bool_and(later = 'kept') FROM workspaces)
		AND (SELECT bool_and(later = 'kept') FROM agents)`).Scan(&kept); err != nil || !kept {
		t.Fatalf("added columns kept = %v, %v", kept, err)
	}
}

func TestReportKeepsFirstValidIDsAndUnlistedWorkspaces(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	rep := full()
	record(t, r, rep, t1)
	check := watchReportWrites(t, r)
	rep.Paseo.Workspaces = append(rep.Paseo.Workspaces[1:], hostclient.Workspace{}, hostclient.Workspace{ID: "w2"})
	rep.Paseo.Agents = append([]hostclient.Agent{{ID: "a1"}, {WorkspaceID: "bad"}}, rep.Paseo.Agents...)
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "a1", WorkspaceID: "bad"})
	record(t, r, rep, t1)
	check("UPDATE w1")
	w, err := r.Workspace(ctx, rep.Name, "w1")
	if err != nil || w == nil || w.Listed || w.Name != "" || w.Directory != "/w/w1" || len(w.Agents) != 2 {
		t.Fatalf("unlisted workspace = %+v, %v", w, err)
	}
	record(t, r, full(), t1)
	check("UPDATE w1")
	rep = full()
	rep.Paseo.Workspaces[0].Name = "rollback"
	rep.Paseo.Agents[0].Title = "\x00"
	if err := r.Record(ctx, rep, t1); err == nil {
		t.Fatal("accepted an invalid agent")
	}
	record(t, r, full(), t1)
	check("")
	rep.Paseo = hostclient.PaseoStatus{Connected: true}
	record(t, r, rep, t1)
	check("DELETE a1, DELETE a2, DELETE a3, DELETE w1, DELETE w2, DELETE w3")
	record(t, r, rep, t1)
	check("")
}

func TestConcurrentReportsStayWholeAndHostScoped(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := r.Attach(ctx, "host-1", newStream, t1); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordStream(ctx, full(), t1, oldStream); err == nil {
		t.Fatal("accepted a replaced stream")
	}
	done := make(chan error, 3)
	for _, name := range []string{"first", "second", "other"} {
		rep := full()
		stream := newStream
		if name == "other" {
			rep.Name, stream = "host-2", ""
		}
		rep.Paseo.Workspaces[0].Name = name
		rep.Paseo.Agents[0].Title = name
		rep.Paseo.Agents[1].ID = name
		go func() { done <- r.RecordStream(ctx, rep, t1, stream) }()
	}
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{"host-1", "host-2"} {
		w, err := r.Workspace(ctx, host, "w1")
		if err != nil || w == nil || len(w.Agents) != 2 || w.Name != w.Agents[0].Title || w.Name != w.Agents[1].ID ||
			(w.Name == "other") != (host == "host-2") {
			t.Fatalf("%s mixed reports: %+v, %v", host, w, err)
		}
	}
	// The stream decides freshness, even if the host's clock went back.
	rep := full()
	rep.CollectedAt = t1.Add(-time.Hour)
	if err := r.RecordStream(ctx, rep, t1, newStream); err != nil {
		t.Fatal(err)
	}
	check := watchReportWrites(t, r)
	if err := r.RecordStream(ctx, rep, t1, newStream); err != nil {
		t.Fatal(err)
	}
	w, err := r.Workspace(ctx, rep.Name, "w1")
	if err != nil || w == nil || w.Name != rep.Paseo.Workspaces[0].Name {
		t.Fatalf("later report = %+v, %v", w, err)
	}
	check("")
}
