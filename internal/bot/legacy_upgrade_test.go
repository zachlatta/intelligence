package bot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// beforeMigration empties the database and migrates it as far as the shipped migration whose name ends
// in suffix, which has not run: db.Migrate goes on from there, as a deploy does.
func (f *engineFixture) beforeMigration(suffix string) {
	f.t.Helper()
	f.exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public;
		CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`)
	files, err := filepath.Glob("../db/migrations/*.sql") // in the order they apply
	if err != nil {
		f.t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, suffix) {
			return
		}
		sql, err := os.ReadFile(file)
		if err != nil {
			f.t.Fatal(err)
		}
		f.exec(string(sql))
		f.exec(`INSERT INTO schema_migrations (version) VALUES ($1)`, strings.TrimSuffix(filepath.Base(file), ".sql"))
	}
	f.t.Fatalf("no migration ends in %s", suffix)
}

// migrate runs the migrations that are left, as a deploy does.
func (f *engineFixture) migrate() {
	f.t.Helper()
	if err := db.Migrate(f.ctx, f.d.Owner); err != nil {
		f.t.Fatal(err)
	}
}

// Upgrading changes no bot that is there: its first turn after it goes on with the session it had, on
// the prompt it had byte for byte (the golden one), though About you is written by then. A bot
// made afterwards has the new prompt and the rules, and so has the old one once its owner says so.
func TestUpgradeKeepsEveryBotsPromptUntilItsOwnerChangesIt(t *testing.T) {
	t.Parallel()
	const botID, turnID = "11111111-2222-4333-8444-555555555555", "66666666-7777-4888-9999-000000000000" // the golden prompt's
	golden := regexp.MustCompile(`(?s)^=== one at a time \(rules ([0-9a-f]{16})\)\n(.*?)\n--- turn\n(.*?)\n\n=== `).
		FindStringSubmatch(strings.ReplaceAll(legacyPromptsGolden, "{skills}", hostclient.BotSkillsDir))
	if golden == nil {
		t.Fatal("no golden prompt of a bot that runs one turn at a time")
	}
	rulesHash, system, turn := golden[1], golden[2], golden[3]

	d := dbtest.New(t)
	f := &engineFixture{fixture: &fixture{t: t, ctx: t.Context(), d: d, clock: &clock{t: t0}, push: &pushed{}}}
	f.s = &Store{DB: d.Owner, Now: f.clock.Now, Push: f.push}
	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	f.beforeMigration("_bot_owner_rules.sql")

	// Before: a bot, its files, and the session its last turn left warm.
	if err := d.Owner.QueryRow(f.ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('ann', 'x', 'role_ann') RETURNING id`).Scan(&f.ann); err != nil {
		t.Fatal(err)
	}
	f.host(f.ann, "host-1")
	f.exec(`INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model)
		VALUES ($1, $2, 'example-bot', 'Example Bot', 'claude', 'claude-opus-5-5', 'claude', 'claude-haiku-5-5')`, botID, f.ann)
	f.exec(`INSERT INTO bot_threads (account_id, bot_id, title, is_default) VALUES ($1, $2, 'Main', true)`, f.ann, botID)
	sums := map[string]string{}
	for path, content := range map[string]string{
		"SOUL.md": "Be kind.", "MEMORY.md": "- A fact.", "pages/plan.md": "# Plan", "memory/2026-12-20.md": "Noted.",
		hostclient.BotSkillPath("alpha"): "---\nname: alpha\ndescription: Alpha summary\n---\nBody.",
		hostclient.BotSkillPath("big"):   strings.Repeat("x", 17<<10),
	} {
		sums[path] = SHA256(content)
		f.exec(`INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class, revision, updated_by) VALUES ($1, $2, $3, $4, $5, 'bot', 1, 'seed')`,
			f.ann, botID, path, content, sums[path])
	}
	f.report("agent-before", "idle", new(f.clock.Now()))
	base, _ := json.Marshal(sums)
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, replied, outcome, host, agent_id, provider, model, runtime, prompt_rules_hash, base_files, end_files,
			created_at, started_at, finished_at, settled_at, collected_at)
		SELECT $1, $2, id, 'message', 'succeeded', true, 'replied', 'host-1', 'agent-before', 'claude', 'claude-opus-5-5', 'paseo', $3, $4, $4, $5, $5, $5, $5, $5
		FROM bot_threads WHERE bot_id = $2`, f.ann, botID, rulesHash, base, f.clock.Now().Add(-time.Minute))

	f.migrate()

	legacy := func(slug string) bool {
		t.Helper()
		b, err := f.s.Get(f.ctx, f.ann, slug)
		if err != nil {
			t.Fatal(err)
		}
		return b.LegacyPrompt
	}
	f.bot(f.ann, "new-bot")
	if !legacy("example-bot") {
		t.Error("the bot from before the upgrade has legacy_prompt false, want true")
	}
	if legacy("new-bot") {
		t.Error("a bot made after the upgrade has legacy_prompt true, want false")
	}
	if _, err := f.s.PutOwnerRules(f.ctx, f.ann, owner, "- Ask before sending.", "new"); err != nil {
		t.Fatal(err)
	}
	start := func(slug string) (string, hostclient.BotTurnStartArgs) {
		t.Helper()
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, "", "Hello")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		cmd, args := f.turnStartArgs(t, m.TurnID)
		args.Prompt, args.TurnPrompt = strings.ReplaceAll(args.Prompt, m.TurnID, turnID), strings.ReplaceAll(args.TurnPrompt, m.TurnID, turnID)
		return cmd, args
	}
	cmd, first := start("example-bot")
	if got, _, _ := strings.Cut(first.Prompt, "\n--- Turn "); got != system {
		t.Errorf("the first system prompt after the upgrade is\n%s\nwant\n%s", got, system)
	}
	// A continuing session is also told its open goals, as it was before.
	want := strings.NewReplacer("0001-01-01T00:00:00Z", f.clock.Now().UTC().Format(time.RFC3339),
		"\n\nNew messages", "\n\n### Your current open goals (avoid creating duplicates)\n\nNone.\n\nNew messages").Replace(turn)
	if strings.TrimSpace(first.TurnPrompt) != want {
		t.Errorf("the first turn prompt after the upgrade is\n%s\nwant\n%s", first.TurnPrompt, want)
	}
	if first.ReuseAgentID != "agent-before" {
		t.Errorf("the first turn after the upgrade continues %q, want the session from before", first.ReuseAgentID)
	}
	const rules = "## About the owner\n\n- Ask before sending."
	// A bot made after the upgrade has the new prompt from its first turn.
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "new-bot", hostclient.BotSkillPath("alpha"), "---\nname: alpha\ndescription: Alpha summary\n---\nBody.", "new"); err != nil {
		t.Fatal(err)
	}
	newPrompt := func(slug string, args hostclient.BotTurnStartArgs) {
		t.Helper()
		for _, want := range []string{rules, "- " + hostclient.BotSkillPath("alpha") + " — Alpha summary\n", "**Shared skills** (fleet-wide:",
			"after a line with only `Details`", "bot notify --reason decision|asked|urgent"} {
			if !strings.Contains(args.Prompt, want) {
				t.Errorf("%s's prompt lacks %q", slug, want)
			}
		}
		for _, old := range []string{"Your memory, skills and pages are yours alone", "Always say, in a line each", "bot notify --title"} {
			if strings.Contains(args.Prompt, old) {
				t.Errorf("%s's prompt has an earlier rule (%q)", slug, old)
			}
		}
	}
	_, args := start("new-bot")
	newPrompt("new-bot", args)

	f.finish(cmd, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-before"}, "")
	f.agent("agent-before", "idle", 2, "Hi.")
	for range 2 {
		f.clock.Add(2 * time.Second)
		f.pass()
	}
	f.collectAll(t)
	off := false
	if _, err := f.s.Update(f.ctx, f.ann, owner, "example-bot", Patch{LegacyPrompt: &off}); err != nil {
		t.Fatal(err)
	}
	_, args = start("example-bot")
	newPrompt("example-bot", args)
	if args.ReuseAgentID != "" {
		t.Errorf("once its owner chose the new prompt, the bot continues %q, want a new session", args.ReuseAgentID)
	}
}

// A proposal from before legacyPrompt says nothing of it: applying it, or undoing it, never moves the
// bot to the new prompt.
func TestProposalFromBeforeLegacyPromptLeavesItAsItIs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "example-bot")
	on := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, b.ID, Patch{LegacyPrompt: &on}); err != nil {
		t.Fatal(err)
	}
	older := func(raw []byte) []byte {
		t.Helper()
		var snap map[string]any
		if err := json.Unmarshal(raw, &snap); err != nil {
			t.Fatal(err)
		}
		if _, ok := snap["legacyPrompt"]; !ok {
			t.Fatalf("a snapshot does not name legacyPrompt: %s", raw)
		}
		delete(snap, "legacyPrompt")
		out, _ := json.Marshal(snap)
		return out
	}
	want := func(when, role string) {
		t.Helper()
		if got, err := f.s.Get(f.ctx, f.ann, b.ID); err != nil || got.Role != role || !got.LegacyPrompt {
			t.Errorf("%s: role %q, legacyPrompt %v (%v), want %q and true", when, got.Role, got.LegacyPrompt, err, role)
		}
	}
	if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
		_, before, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", b.ID, "", json.RawMessage(`{"role":"Waters the plants."}`))
		if err != nil {
			return err
		}
		before, proposed = older(before), older(proposed)
		_, after, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_update", b.ID, before, proposed)
		if err != nil || stale {
			t.Fatalf("apply: stale %v, %v", stale, err)
		}
		var mid Bot
		if mid, err = loadBot(f.ctx, tx, f.ann, b.ID, false); err != nil || mid.Role != "Waters the plants." || !mid.LegacyPrompt {
			t.Errorf("applied: role %q, legacyPrompt %v (%v)", mid.Role, mid.LegacyPrompt, err)
		}
		_, err = f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_update", b.ID, before, older(after))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want("undone", b.Role)
}
