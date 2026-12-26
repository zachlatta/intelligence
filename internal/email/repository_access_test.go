package email

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// An email that starts a setup of a repository asks GitHub once, while no transaction of its own is
// open, and is kept once. One the App does not reach is kept as ignored, with why.
func TestAnEmailsSetupAsksGitHubWithNothingLocked(t *testing.T) {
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
	def.Trigger, def.Email = workflow.TriggerEmail, &workflow.EmailFilter{From: []string{"sender@example.com"}}
	wf, err := eng.CreateWorkflow(ctx, acct.ID, "Set up by email", "d", def)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflows SET builtin = $2 WHERE id = $1`, wf, workflow.BuiltinRepositorySetup); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: d.Owner, Engine: eng, Now: time.Now}
	for _, tc := range []struct{ id, says, decision, reason string }{
		{"gmail-1", "Please set up github.com/example/demo", "started", ""},
		{"gmail-2", "Please set up github.com/example/other", "ignored", "the GitHub App cannot reach it"},
	} {
		asked = 0
		g := GmailMessage{ID: tc.id, ThreadID: "thread-" + tc.id, Payload: Part{MimeType: "text/plain",
			Headers: []Header{{Name: "From", Value: "sender@example.com"}, {Name: "Subject", Value: "Set up"},
				{Name: "Authentication-Results", Value: "mx.google.com; dmarc=pass (p=NONE) header.from=example.com"}},
			Body: Body{Data: base64.RawURLEncoding.EncodeToString([]byte(tc.says))}}}
		if err := svc.keep(ctx, acct.ID, g, func(txCtx context.Context, tx pgx.Tx, m workflow.Mail) (decision, error) {
			return svc.route(txCtx, tx, acct.ID, nil, g, m)
		}); err != nil {
			t.Fatal(err)
		}
		var decision, reason string
		if err := d.Owner.QueryRow(ctx, `SELECT decision, reason FROM emails WHERE gmail_id = $1`, tc.id).Scan(&decision, &reason); err != nil {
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
