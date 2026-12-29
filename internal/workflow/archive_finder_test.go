package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestArchiveFinderNeedsOneConnection: the finder's agent is read through the transaction that has the run,
// which may have the pool's last connection.
func TestArchiveFinderNeedsOneConnection(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	command := func(result string) string {
		return g.one(`INSERT INTO commands(id,host,kind,args,status,result,created_at,expires_at)
			VALUES(gen_random_uuid(),'builder','create_agent','{}','succeeded',$1::jsonb,now(),now()) RETURNING id::text`, result)
	}
	found, none, gone := command(`{"agentId":"finder-1"}`), command(`{}`), "00000000-0000-4000-8000-000000000000"
	for range g.p.Config().MaxConns - 1 {
		c, err := g.p.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, c := range []struct{ name, command, want string }{
		{"it began", found, "finder-1"}, {"it never began", none, ""}, {"its command is gone", gone, ""},
	} {
		var got string
		err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "DELETE FROM commands WHERE kind='archive_agent'"); err != nil {
				return err
			}
			if err := g.engine().archiveFinder(ctx, tx, run{Host: "builder", ProjectCommand: &c.command}); err != nil {
				return err
			}
			return tx.QueryRow(ctx, "SELECT coalesce(max(args->>'agentId'),'') FROM commands WHERE kind='archive_agent'").Scan(&got)
		})
		if err != nil || got != c.want {
			t.Errorf("%s: archives %q (%v), want %q", c.name, got, err, c.want)
		}
	}
}
