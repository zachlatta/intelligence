package voicememo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A voice memo that starts a setup of a repository asks GitHub once, while no transaction of its own
// is open, and is kept once. One the App does not reach is kept as ignored, with why.
func TestAVoiceMemosSetupAsksGitHubWithNothingLocked(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	acct, err := accounts.New(d.Owner, roles).Create(ctx, "alice", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}
	if err := dbtest.ContainerHost(ctx, d, acct.ID, "box-1"); err != nil {
		t.Fatal(err)
	}
	asked := 0
	eng := workflow.NewEngine(d.Owner, time.Now)
	eng.ContainerRuntime = true
	eng.RepositoryAccess = func(ctx context.Context, _ int64, repo string) error {
		asked++
		if n, err := dbtest.OpenTransactions(ctx, d); err != nil || n != 0 {
			t.Errorf("GitHub is asked with %d transactions open (%v)", n, err)
		}
		if repo != "github.com/example/demo" {
			return &workflow.Refusal{Msg: "the GitHub App cannot reach it"}
		}
		return nil
	}
	def := workflow.RepositorySetup
	def.Trigger, def.VoiceMemo = workflow.TriggerVoiceMemo, &workflow.VoiceMemoFilter{}
	wf, err := eng.CreateWorkflow(ctx, acct.ID, "Set up by voice", "d", def)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflows SET builtin = $2 WHERE id = $1`, wf, workflow.BuiltinRepositorySetup); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: d.Owner, Engine: eng}
	for _, tc := range []struct{ id, says, decision, reason string }{
		{"rec-1", "Set up github.com/example/demo", "started", "Started run"},
		{"rec-2", "Set up github.com/example/other", "ignored", "the GitHub App cannot reach it"},
	} {
		asked = 0
		memo := workflow.VoiceMemo{Source: "apple_voice_memos", Account: "owner", ID: tc.id, Title: "Set up", Transcript: tc.says, RecordedAt: time.Now().UTC().Format(time.RFC3339)}
		if err := svc.keep(ctx, acct.ID, memo, true); err != nil {
			t.Fatal(err)
		}
		var decision, reason string
		if err := d.Owner.QueryRow(ctx, `SELECT decision, reason FROM voice_memos WHERE recording_id = $1`, tc.id).Scan(&decision, &reason); err != nil {
			t.Fatal(err)
		}
		if asked != 1 || decision != tc.decision || !strings.Contains(reason, tc.reason) {
			t.Errorf("%s: asked %d times, %s: %s", tc.says, asked, decision, reason)
		}
	}
	var runs int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_runs`).Scan(&runs); err != nil || runs != 1 {
		t.Errorf("%d runs (%v), want one", runs, err)
	}
}
