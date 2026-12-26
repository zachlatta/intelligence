package scheduler

import (
	"strings"
	"testing"
	"time"
)

// A new container run that an agent launched waits in its pool while its repository is full; with the
// switch off it is placed, and recorded.
func TestANewContainerRunWaitsWhileItsRepositoryIsFull(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		f := setup(t)
		f.s.RepositoryLimit = on
		f.host("box-1", hostSpec{})
		f.exec(`UPDATE workflow_versions SET definition = '{"steps": [{"id": "build"}, {"id": "land"}]}' WHERE workflow_id = $1`, f.wf)
		const repo = "https://github.com/example-org/app"
		landed := f.run("paseo", "h1", "landed", time.Hour)
		f.exec(`UPDATE workflow_runs SET status = 'succeeded', repo = $2, finished_at = $3 WHERE id = $1`, landed, repo, f.now)
		f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) VALUES ($1, 1, $2, 'landed', '')`, landed, f.now)
		var open string
		for range 4 {
			open = f.run("paseo", "h1", "open", time.Hour)
			f.exec(`UPDATE workflow_runs SET status = 'running', repo = $2, orchestrator_id = 'o' WHERE id = $1`, open, repo)
		}
		f.exec(`INSERT INTO agent_approval_tokens (id, account_id, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
			VALUES ('00000000-0000-4000-8000-000000000001', 1, 'box-1', 'all', '{launch}', 3600, 'x', now())`)
		id := f.enqueue("new", Request{}, time.Minute)
		f.exec(`UPDATE workflow_runs SET repo = $2, agent_token_id = '00000000-0000-4000-8000-000000000001' WHERE id = $1`, id, repo)
		f.pass()
		status, reason := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, id), f.str(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, id)
		if !on {
			if status != "starting" {
				t.Errorf("switched off: %s (%s), want it placed", status, reason)
			}
			if n := f.num(`SELECT count(*) FROM repository_limit_holds WHERE run_id = $1 AND NOT enforced AND repository = 'example-org/app'`, id); n != 1 {
				t.Errorf("switched off: %d records of it, want one", n)
			}
			continue
		}
		if status != "queued" || !strings.Contains(reason, "example-org/app already has 4 open runs still to land") {
			t.Fatalf("switched on: %s (%s), want it to wait for its repository", status, reason)
		}
		f.exec(`UPDATE workflow_runs SET status = 'failed', finished_at = $2 WHERE id = $1`, open, f.now)
		f.pass()
		if status := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, id); status != "starting" {
			t.Errorf("one ended: %s, want it placed", status)
		}
	}
}
