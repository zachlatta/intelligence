package devbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Runs that wait for their repository are no reason to rent a box: another host would not start them.
func TestRunsThatWaitForTheirRepositoryRentNoBox(t *testing.T) {
	t.Parallel()
	now := t0
	for _, on := range []bool{false, true} {
		f := setup(t)
		f.exec(`UPDATE workflow_versions SET definition = '{"trigger":"task","steps":[{"id":"build"},{"id":"land"}]}' WHERE workflow_id = $1`, f.workflow)
		f.exec(`INSERT INTO agent_approval_tokens (id, account_id, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
			VALUES ('00000000-0000-4000-8000-000000000001', $1, 'seed-host', 'all', '{launch}', 3600, 'x', now())`, f.accountID)
		for range 3 {
			id := f.queueForBox(now.Add(-time.Hour))
			f.exec(`UPDATE workflow_runs SET agent_token_id = '00000000-0000-4000-8000-000000000001' WHERE id = $1`, id)
		}
		for i := range 5 {
			id := f.insertRun("seed-host", workflow.Running, now.Add(-time.Hour))
			f.exec(`UPDATE workflow_runs SET repo = '/w/app', orchestrator_id = 'o' WHERE id = $1`, id)
			if i == 0 {
				f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) VALUES ($1, $2, $3, 'landed', '')`, id, f.accountID, now)
			}
		}
		_, det := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
		det.RepositoryLimit = on
		boxes, err := det.Detect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 1, true: 0}[on]; len(boxes) != want {
			t.Errorf("limit on %v: %d boxes proposed, want %d", on, len(boxes), want)
		}
	}
}
