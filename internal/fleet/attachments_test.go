package fleet

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A continued turn's TurnPrompt has notes its Prompt lacks, so Prompt does not end with it: the turn
// section of Prompt still gets the file's path, and the history before it keeps its reference.
func TestBotTurnAttachmentsResolveInBothPrompts(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	const turnID = "11111111-2222-4333-8444-555555555555"
	var account int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('test', '-', 'test_role') RETURNING id`).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', $1, 'h', now())`, account); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO attachments (account_id, name, media_type, data) VALUES ($1, 'shot.png', 'image/png', 'png') RETURNING id::text`, account).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ref := "[attachment:" + id + "]"
	head := "--- Turn " + turnID + " (bot chief, message) ---\n"
	history := "# Rules\n\nEarlier: " + ref + "\n"
	for name, notes := range map[string]string{"the same turn part": "", "continuing notes": "\nIt is now later.\n"} {
		raw, err := json.Marshal(hostclient.BotTurnStartArgs{
			BotID: "66666666-7777-4888-9999-000000000000", TurnID: turnID, Provider: "claude",
			Prompt: history + head + "Look at " + ref, TurnPrompt: head + notes + "Look at " + ref,
		})
		if err != nil {
			t.Fatal(err)
		}
		var got hostclient.BotTurnStartArgs
		if err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
			out, err := resolveImages(ctx, tx, "host-1", hostclient.BotTurnStartKind, raw)
			if err != nil {
				return err
			}
			return json.Unmarshal(out, &got)
		}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got.Attachments) != 1 {
			t.Fatalf("%s: attachments = %+v", name, got.Attachments)
		}
		path := got.Attachments[0].Path()
		if !strings.Contains(got.TurnPrompt, path) || strings.Contains(got.TurnPrompt, ref) {
			t.Errorf("%s: turn prompt = %q", name, got.TurnPrompt)
		}
		turn, ok := strings.CutPrefix(got.Prompt, history+head)
		if !ok || !strings.Contains(turn, path) || strings.Contains(turn, ref) {
			t.Errorf("%s: prompt = %q", name, got.Prompt)
		}
	}
}

// A V2 run's command with an attachment still names the run's container: without it, the host would run it on
// its own daemon, where the container's directories and agents do not exist.
func TestAttachmentsKeepTheRunsContainer(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	const run = "0123abcd-0000-4000-8000-000000000001"
	var account int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('test', '-', 'test_role') RETURNING id`).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', $1, 'h', now())`, account); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO attachments (account_id, name, media_type, data) VALUES ($1, 'shot.png', 'image/png', 'png') RETURNING id::text`, account).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ref := "[attachment:" + id + "]"
	for kind, args := range map[string]any{
		hostclient.CreateAgentKind: hostclient.CreateAgentArgs{Cwd: "/work/home", Provider: "claude", Prompt: "Look at " + ref},
		hostclient.CreateWorkspaceKind: hostclient.CreateWorkspaceArgs{Cwd: "/work/app", Agent: &hostclient.CreateAgentArgs{
			Provider: "claude", Prompt: "Look at " + ref}},
		hostclient.SendMessageKind: hostclient.AgentArgs{AgentID: "a1", Text: "Look at " + ref},
	} {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		inRun, err := hostclient.WithRunContainer(raw, run)
		if err != nil {
			t.Fatal(err)
		}
		for want, args := range map[string]json.RawMessage{run: inRun, "": raw} {
			var out json.RawMessage
			if err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
				var err error
				out, err = resolveImages(ctx, tx, "host-1", kind, args)
				return err
			}); err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			if got, err := hostclient.RunContainerOf(kind, out); err != nil || got != want {
				t.Errorf("%s: run container %q (%v), want %q", kind, got, err, want)
			}
			if !strings.Contains(string(out), `"attachments":[`) || strings.Contains(string(out), ref) {
				t.Errorf("%s: the attachment is not in its command", kind)
			}
		}
	}
}
