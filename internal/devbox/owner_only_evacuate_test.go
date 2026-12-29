package devbox_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run that leaves its box while it waits on an ask that is the owner's alone, or for a secret, waits
// on it at home, with its text and reason. The answer starts it there, told what it had asked and what
// came meanwhile. A run on an ordinary ask goes on at home without the answer.
func TestARunLeavingABoxKeepsAnOwnerOnlyAsk(t *testing.T) {
	t.Parallel()
	const question, answer, news = "May the run go on?", "Go on, carefully.", "Something else came up"
	for _, by := range []string{"money", "destructive", "security", "secret", "scope-change"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			box, err := secretbox.New("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
			if err != nil {
				t.Fatal(err)
			}
			f.eng.SecretBox = box
			f.allow("example/app")
			f.landAfter("ship")
			run := f.running("/w/app")
			f.exec(`UPDATE workflow_runs SET step = 2 WHERE id = $1`, run)
			ask := workflow.Move{Move: "ask", Note: question, BlockedBy: by}
			if by == "secret" {
				ask.BlockedBy, ask.Why = "other", "an account"
			}
			if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, ask); err != nil {
				t.Fatal(err)
			}
			if by == "secret" {
				// a box takes no ask for a secret, so this one is from before it got there
				f.exec(`INSERT INTO workflow_run_secrets (run_id, account_id, ask_event_id, name, status, created_at)
					SELECT run_id, account_id, id, 'Registry key', 'pending', at FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run)
			}
			if err := pgx.BeginFunc(t.Context(), f.d.Owner, func(tx pgx.Tx) error {
				return f.eng.MessageTx(t.Context(), tx, f.accountID, run, news, "Read it.")
			}); err != nil {
				t.Fatal(err)
			}
			shown := func() string {
				t.Helper()
				return f.text(`SELECT status || ' ' || ask_blocked_by || ' ' || (SELECT count(*) FROM needs_you n WHERE n.id::text = r.id::text) || ' '
					|| (SELECT count(*) FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.status = 'pending') || ' ' || note FROM workflow_runs r WHERE id = $1`, run)
			}
			before := shown()
			if !strings.HasPrefix(before, "waiting "+ask.BlockedBy+" 1 ") || !strings.HasSuffix(before, question) {
				t.Fatalf("setup: %q", before)
			}
			f.saved(run, "11111111-1111-4111-8111-111111111111", "", f.now)
			if err := f.eng.EvacuateFromDevbox(t.Context(), f.accountID, run, "its box expired"); err != nil {
				t.Fatal(err)
			}
			f.on(run, "seed-host", "after its box expired")
			if by == "scope-change" {
				if s := f.status(run); s != workflow.Queued {
					t.Errorf("a run on an ordinary ask is %s", s)
				}
				return
			}
			f.now = f.now.Add(time.Minute)
			f.load("seed-host", 5)
			f.pass() // room at home does not start it without the answer
			if after := shown(); after != before {
				t.Fatalf("leaving the box changed the owner's ask:\n got %q\nwant %q", after, before)
			}
			if by == "secret" {
				id := f.text(`SELECT id::text FROM workflow_run_secrets WHERE run_id = $1`, run)
				err = f.eng.SubmitSecretsFromBrowser(t.Context(), f.accountID, "owner", run, []workflow.SecretSubmission{{ID: id, Value: "made-up-registry-value"}}, answer, false)
			} else {
				err = f.eng.ReplyFromBrowser(t.Context(), f.accountID, run, answer, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			prompt := f.startsAtHome(run)
			for _, want := range []string{question, answer, news} {
				if strings.Count(prompt, want) != 1 {
					t.Errorf("the agent at home reads %q %d times, want once", want, strings.Count(prompt, want))
				}
			}
			if by == "secret" && (!strings.Contains(prompt, "intelligence secret env --run "+run) || strings.Contains(prompt, "made-up-registry-value")) {
				t.Error("the agent at home is not told how to fetch the secret, or is told the secret")
			}
		})
	}
}
