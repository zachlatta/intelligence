package bot

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestNewBotDefaultsToOwnerMainWithBackgroundThread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Default Store.Create starts with owner_main on and its background thread created in the same transaction.
	b, err := f.s.Create(f.ctx, f.ann, owner, spec("fresh"))
	if err != nil {
		t.Fatalf("Create default: %v", err)
	}
	if !b.OwnerMain {
		t.Fatalf("new bot OwnerMain = false, want true")
	}
	if b.BackgroundThreadID == "" || b.BackgroundThreadID == b.DefaultThreadID {
		t.Fatalf("new bot BackgroundThreadID = %q (default %q), want dedicated background thread", b.BackgroundThreadID, b.DefaultThreadID)
	}
	var bgTitle string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT title FROM bot_threads WHERE id = $1 AND bot_id = $2 AND is_background`, b.BackgroundThreadID, b.ID).Scan(&bgTitle); err != nil || bgTitle != backgroundTitle {
		t.Fatalf("background thread = %q err=%v, want %q", bgTitle, err, backgroundTitle)
	}

	// Explicit OwnerMain=false is kept and creates no background thread.
	off := false
	spOff := spec("explicit-off")
	spOff.OwnerMain = &off
	bo, err := f.s.Create(f.ctx, f.ann, owner, spOff)
	if err != nil {
		t.Fatalf("Create explicit off: %v", err)
	}
	if bo.OwnerMain || bo.BackgroundThreadID != "" {
		t.Fatalf("explicit-off bot = ownerMain:%v bg:%q, want false and empty", bo.OwnerMain, bo.BackgroundThreadID)
	}

	// Paseo with a repository (checkout path or repo URL) starts with owner_main off without an error.
	paseoRepo := spec("paseo-repo")
	paseoRepo.Repo = "/srv/example"
	pr, err := f.s.Create(f.ctx, f.ann, owner, paseoRepo)
	if err != nil {
		t.Fatalf("Create paseo+repo: %v", err)
	}
	if pr.OwnerMain || pr.BackgroundThreadID != "" {
		t.Fatalf("paseo+repo bot = ownerMain:%v bg:%q, want false and empty", pr.OwnerMain, pr.BackgroundThreadID)
	}

	paseoURL := spec("paseo-url")
	paseoURL.RepoURL = "github.com/example/app"
	pu, err := f.s.Create(f.ctx, f.ann, owner, paseoURL)
	if err != nil {
		t.Fatalf("Create paseo+repoUrl: %v", err)
	}
	if pu.OwnerMain || pu.BackgroundThreadID != "" {
		t.Fatalf("paseo+repoUrl bot = ownerMain:%v bg:%q, want false and empty", pu.OwnerMain, pu.BackgroundThreadID)
	}

	// Asking for ownerMain by name on a Paseo bot with a repository is refused, and nothing is created.
	on := true
	for _, tc := range []struct {
		slug, repo, url string
	}{
		{"paseo-repo-on", "/srv/example", ""},
		{"paseo-url-on", "", "github.com/example/app"},
	} {
		sp := spec(tc.slug)
		sp.Repo, sp.RepoURL, sp.OwnerMain = tc.repo, tc.url, &on
		_, err := f.s.Create(f.ctx, f.ann, owner, sp)
		wantStatus(t, err, 400)
		if !strings.Contains(err.Error(), "share one checkout") {
			t.Fatalf("%s err = %v, want share one checkout refusal", tc.slug, err)
		}
		if _, gerr := f.s.Get(f.ctx, f.ann, tc.slug); gerr != ErrNotFound {
			t.Fatalf("%s was created despite refusal: err=%v", tc.slug, gerr)
		}
	}

	// Container with a repository does not share a checkout, so it starts with owner_main on, and explicit off is kept.
	contRepo := spec("container-repo")
	contRepo.Runtime = RuntimeContainer
	contRepo.RepoURL = "github.com/example/app"
	cr, err := f.s.Create(f.ctx, f.ann, owner, contRepo)
	if err != nil {
		t.Fatalf("Create container+repoUrl: %v", err)
	}
	if !cr.OwnerMain || cr.BackgroundThreadID == "" {
		t.Fatalf("container+repoUrl bot = ownerMain:%v bg:%q, want true and background thread", cr.OwnerMain, cr.BackgroundThreadID)
	}
	contOff := spec("container-repo-off")
	contOff.Runtime = RuntimeContainer
	contOff.RepoURL = "github.com/example/app"
	contOff.OwnerMain = &off
	co, err := f.s.Create(f.ctx, f.ann, owner, contOff)
	if err != nil {
		t.Fatalf("Create container+repoUrl explicit off: %v", err)
	}
	if co.OwnerMain || co.BackgroundThreadID != "" {
		t.Fatalf("container+repoUrl explicit off = ownerMain:%v bg:%q, want false and empty", co.OwnerMain, co.BackgroundThreadID)
	}
}

func TestNewBotProposalOwnerMainDefaultAndLegacyAndUndo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	runCreate := func(rawJSON string) (Bot, []byte, []byte, error) {
		t.Helper()
		var (
			proposedJSON []byte
			afterJSON    []byte
			createdID    string
		)
		err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			var err error
			_, _, proposedJSON, err = f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_create", "", "", json.RawMessage(rawJSON))
			if err != nil {
				return err
			}
			var stale bool
			createdID, afterJSON, stale, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", "", nil, proposedJSON)
			if err != nil || stale {
				return err
			}
			return nil
		})
		if err != nil {
			return Bot{}, proposedJSON, afterJSON, err
		}
		b, err := f.s.Get(f.ctx, f.ann, createdID)
		return b, proposedJSON, afterJSON, err
	}

	// 1. Default bot_create proposal creates with owner_main on and background thread; Undo still works.
	b, propJSON, afterJSON, err := runCreate(`{"slug":"prop-on","name":"Prop On","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`)
	if err != nil {
		t.Fatalf("propose+apply default: %v", err)
	}
	if !b.OwnerMain || b.BackgroundThreadID == "" {
		t.Fatalf("proposed default bot = ownerMain:%v bg:%q, want true and background thread", b.OwnerMain, b.BackgroundThreadID)
	}
	var snap BotSnapshot
	if err := json.Unmarshal(propJSON, &snap); err != nil || !snap.OwnerMain {
		t.Fatalf("proposed snapshot = %+v (err=%v), want OwnerMain=true", snap, err)
	}
	if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		_, err := f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", b.ID, nil, afterJSON)
		return err
	}); err != nil {
		t.Fatalf("UndoProposalTx bot_create with owner_main: %v", err)
	}
	var deleted bool
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT deleted_at IS NOT NULL FROM bots WHERE id = $1`, b.ID).Scan(&deleted); err != nil || !deleted {
		t.Fatalf("undone bot deleted=%v err=%v", deleted, err)
	}

	// 2. Explicit ownerMain: false in bot_create proposal is kept.
	off, _, _, err := runCreate(`{"slug":"prop-off","name":"Prop Off","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","ownerMain":false}`)
	if err != nil {
		t.Fatalf("propose+apply explicit off: %v", err)
	}
	if off.OwnerMain || off.BackgroundThreadID != "" {
		t.Fatalf("proposed explicit-off bot = ownerMain:%v bg:%q, want false and empty", off.OwnerMain, off.BackgroundThreadID)
	}

	// 3. Paseo + repo omitted -> off without error; explicit true -> refused and nothing made.
	repoOff, _, _, err := runCreate(`{"slug":"prop-repo","name":"Prop Repo","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","repo":"/srv/example"}`)
	if err != nil {
		t.Fatalf("propose+apply paseo+repo: %v", err)
	}
	if repoOff.OwnerMain || repoOff.BackgroundThreadID != "" {
		t.Fatalf("proposed paseo+repo = ownerMain:%v bg:%q, want false and empty", repoOff.OwnerMain, repoOff.BackgroundThreadID)
	}
	_, _, _, err = runCreate(`{"slug":"prop-repo-bad","name":"Prop Repo Bad","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","repo":"/srv/example","ownerMain":true}`)
	if err == nil || !strings.Contains(err.Error(), "share one checkout") {
		t.Fatalf("propose paseo+repo+ownerMain=true err = %v, want share one checkout refusal", err)
	}
	if _, gerr := f.s.Get(f.ctx, f.ann, "prop-repo-bad"); gerr != ErrNotFound {
		t.Fatalf("refused proposal created bot: err=%v", gerr)
	}

	// 4. Container + repo omitted -> on with background thread.
	contOn, _, _, err := runCreate(`{"slug":"prop-cont","name":"Prop Cont","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","runtime":"container","repoUrl":"github.com/example/app"}`)
	if err != nil {
		t.Fatalf("propose+apply container+repo: %v", err)
	}
	if !contOn.OwnerMain || contOn.BackgroundThreadID == "" {
		t.Fatalf("proposed container+repo = ownerMain:%v bg:%q, want true and background thread", contOn.OwnerMain, contOn.BackgroundThreadID)
	}

	// 5. A create proposal that was waiting before this change (missing ownerMain in proposed_state) is applied as off.
	legacyProposed := json.RawMessage(`{"slug":"legacy-wait","name":"Legacy Wait","template":"blank","status":"active","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","runtime":"paseo","notifyPolicy":"important"}`)
	var legacyID string
	if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		var err error
		legacyID, _, _, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", "", nil, legacyProposed)
		return err
	}); err != nil {
		t.Fatalf("apply legacy proposal: %v", err)
	}
	legacyBot, err := f.s.Get(f.ctx, f.ann, legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if legacyBot.OwnerMain || legacyBot.BackgroundThreadID != "" {
		t.Fatalf("legacy pre-change proposal applied as ownerMain:%v bg:%q, want false and empty", legacyBot.OwnerMain, legacyBot.BackgroundThreadID)
	}
}

// TestNewBotMainChatHoldsOnlyOwnerMessagesByDefault is the point of Part A: a brand-new bot
// (without toggling Settings) receives a message from its owner, one from another bot, and a
// routine; its main chat holds only the owner's message and its answer.
func TestNewBotMainChatHoldsOnlyOwnerMessagesByDefault(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()

	chief := f.bot(f.ann, "chief")
	f.primary(chief)
	helper := f.bot(f.ann, "helper")
	if !helper.OwnerMain || helper.BackgroundThreadID == "" {
		t.Fatalf("new helper bot = ownerMain:%v bg:%q, want true and background thread", helper.OwnerMain, helper.BackgroundThreadID)
	}

	// 1. Owner messages helper.
	ownerMsg := f.post1("helper", owner, NewMessage{Text: "How is the garden?"})
	if ownerMsg.ThreadID != helper.DefaultThreadID {
		t.Fatalf("owner message thread = %q, want main %q", ownerMsg.ThreadID, helper.DefaultThreadID)
	}
	f.does(ownerMsg.TurnID, "a-main", "Tomatoes are ripe.")

	// 2. Another bot delegates to helper (no thread specified).
	chiefMsg := f.post1("chief", owner, NewMessage{Text: "Ask helper to check hoses."})
	f.pass()
	f.run(chiefMsg.TurnID, "a-chief")
	delRes, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", chiefMsg.TurnID, "helper", "Check the hoses.", DelegateOptions{NoAnswer: true})
	if err != nil {
		t.Fatalf("DelegateWithOptions: %v", err)
	}
	botMsg := delRes.Message
	if botMsg.ThreadID != helper.BackgroundThreadID {
		t.Fatalf("other bot message thread = %q, want background %q", botMsg.ThreadID, helper.BackgroundThreadID)
	}
	f.does(botMsg.TurnID, "a-bg", "Hoses look fine.")
	f.says(chiefMsg.TurnID, "Asked helper.")

	// 3. Routine runs on helper (default postsToMain: false).
	rName, rInst, rEvery := "Moisture check", "Check soil moisture.", "1h"
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "helper", RoutineSpec{
		Name:         &rName,
		Instructions: &rInst,
		Every:        &rEvery,
	})
	if err != nil {
		t.Fatalf("CreateRoutine: %v", err)
	}
	turnID, err := f.s.RunRoutine(f.ctx, f.ann, owner, "helper", r.ID)
	if err != nil {
		t.Fatalf("RunRoutine: %v", err)
	}
	f.does(turnID, "a-routine", "Moisture is 42%.")

	// Main chat holds ONLY the owner's message and its answer.
	f.wantChat("main chat", helper.DefaultThreadID,
		"user owner: How is the garden?",
		"bot bot: Tomatoes are ripe.",
	)
	// Background holds the other bot's message + answer and the routine's reply.
	f.wantChat("background thread", helper.BackgroundThreadID,
		"user bot: Check the hoses.",
		"bot bot: Hoses look fine.",
		"bot routine: Moisture is 42%.",
	)
}
