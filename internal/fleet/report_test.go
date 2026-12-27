package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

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

	// How full a context is changes by itself: known, more, with another window, and forgotten as the agent is closed.
	context := func(tokens, window int64, writes, want string) {
		t.Helper()
		a[0].ContextTokens, a[0].ContextWindow = tokens, window
		record(t, r, rep, t1)
		check(writes)
		record(t, r, rep, t1)
		check("")
		var got string
		if err := r.p.QueryRow(ctx, `SELECT coalesce(context_tokens::text, 'none') || ' of ' || coalesce(context_window::text, 'none')
			FROM agents WHERE id = $1`, a[0].ID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("context = %q, want %q", got, want)
		}
	}
	write := "UPDATE " + a[0].ID
	context(240_000, 1_000_000, write, "240000 of 1000000")
	context(250_000, 1_000_000, write, "250000 of 1000000")
	context(250_000, 200_000, write, "250000 of 200000")
	context(0, 0, write, "none of none")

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
	d := dbtest.New(t)
	// One connection each, so the warm registry's is the one that reported before the migration.
	registry := func() *Registry {
		cfg, err := pgxpool.ParseConfig(d.OwnerURL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 1
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return New(p)
	}
	backend := func(r *Registry) (pid int) {
		t.Helper()
		if err := r.p.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
		return pid
	}
	warm, rep := registry(), full()
	record(t, warm, rep, t1)
	record(t, warm, rep, t1)
	before := backend(warm)
	// These views read whole rows, so a migration has to drop them to add a column.
	if _, err := d.Owner.Exec(ctx, `DROP VIEW recorded_workspaces, recorded_agents CASCADE;
		ALTER TABLE workspaces ADD COLUMN later text NOT NULL DEFAULT 'default';
		ALTER TABLE agents ADD COLUMN later text NOT NULL DEFAULT 'default';
		UPDATE workspaces SET later = 'set' WHERE id = 'w1';
		UPDATE agents SET later = 'set' WHERE id = 'a1'`); err != nil {
		t.Fatal(err)
	}
	check := watchReportWrites(t, New(d.Owner))
	for _, c := range []struct {
		name string
		r    *Registry
	}{{"warm connection", warm}, {"new connection", registry()}} {
		if err := c.r.Record(ctx, rep, t1); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		check("")
		rep.Paseo.Workspaces[0].Name = c.name
		record(t, c.r, rep, t1)
		check("UPDATE w1")
		rep.Paseo.Agents[0].Title = c.name
		record(t, c.r, rep, t1)
		check("UPDATE a1")
		var later string
		if err := d.Owner.QueryRow(ctx, `SELECT string_agg(id || ' ' || later, ', ' ORDER BY id)
			FROM (SELECT id, later FROM workspaces UNION ALL SELECT id, later FROM agents) x`).Scan(&later); err != nil {
			t.Fatal(err)
		}
		if want := "a1 set, a2 default, a3 default, w1 set, w2 default, w3 default"; later != want {
			t.Errorf("%s: added columns = %q, want %q", c.name, later, want)
		}
	}
	if after := backend(warm); after != before {
		t.Fatalf("reported on connection %d, not the warm %d", after, before)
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
