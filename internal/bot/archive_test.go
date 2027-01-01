package bot

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f *fixture) routineOf(ref, name string, set func(*RoutineSpec)) Routine {
	f.t.Helper()
	text, every := "Look around.", "1h"
	in := RoutineSpec{Name: &name, Instructions: &text, Every: &every}
	if set != nil {
		set(&in)
	}
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, ref, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func once(at time.Time) func(*RoutineSpec) {
	s := at.Format(time.RFC3339)
	return func(in *RoutineSpec) { in.Every, in.At = nil, &s }
}

func pausedSpec(in *RoutineSpec) { s := RoutinePaused; in.Status = &s }

func (f *fixture) archive(ref string) {
	f.t.Helper()
	if err := f.s.Delete(f.ctx, f.ann, owner, ref); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) unarchive(ref, slug string) Unarchived {
	f.t.Helper()
	out, err := f.s.Unarchive(f.ctx, f.ann, owner, ref, slug)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fixture) wantRoutine(id, status, reason string, next bool) {
	f.t.Helper()
	var st, why string
	var at *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, status_reason, next_at FROM bot_routines WHERE id = $1`, id).Scan(&st, &why, &at); err != nil {
		f.t.Fatal(err)
	}
	if st != status || why != reason || (at != nil) != next || at != nil && !at.After(f.clock.Now()) {
		f.t.Errorf("routine = %s %q next %v, want %s %q, a next run after now: %v", st, why, at, status, reason, next)
	}
}

// everything is all rows of what archiving and bringing back touch, to show that nothing changed.
func (f *fixture) everything() string {
	f.t.Helper()
	var out []string
	for _, table := range []string{"bots", "bot_threads", "bot_messages", "bot_files", "bot_routines", "bot_routine_firings", "bot_turns", "bot_goals", "agent_approval_tokens", "bot_archives"} {
		var s string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(string_agg(to_jsonb(t)::text, E'\n' ORDER BY to_jsonb(t)::text), '') FROM `+table+` t`).Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, table+"\n"+s)
	}
	return strings.Join(out, "\n\n")
}

func TestUnarchiveBringsTheBotBackAsItWas(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sp := spec("scout")
	sp.Primary, sp.AllowEmergencyNotices, sp.Files = true, true, map[string]string{"NOTES.md": "The ferry leaves at nine."}
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	f.say(b, "user", "Keep an eye on the ferry.")
	active := f.routineOf("scout", "Active", nil)
	paused := f.routineOf("scout", "Paused", pausedSpec)
	failing := f.routineOf("scout", "Failing", nil)
	f.exec(`UPDATE bot_routines SET status = 'auto_paused', status_reason = 'failed 5 times', next_at = NULL WHERE id = $1`, failing.ID)
	before := f.routineOf("scout", "Ended before", nil)
	f.exec(`UPDATE bot_routines SET status = 'ended', status_reason = 'its one time passed', next_at = NULL WHERE id = $1`, before.ID)
	passed := f.routineOf("scout", "Passed", once(t0.Add(time.Hour)))
	coming := f.routineOf("scout", "Coming", once(t0.Add(72*time.Hour)))

	f.archive("scout")
	for _, r := range []Routine{active, paused, failing, passed, coming} {
		f.wantRoutine(r.ID, RoutineEnded, endedWithBot, false)
	}
	f.clock.Add(24*time.Hour + 30*time.Minute)
	out := f.unarchive("scout", "")
	if out.Already || out.Bot.ID != b.ID || out.Bot.Slug != "scout" || out.Bot.Status != StatusActive || !out.Bot.Primary || !out.Bot.AllowEmergencyNotices {
		t.Errorf("back = %+v", out)
	}
	if want := []string{"The one-time routine “Passed” stays ended: its time has passed."}; !slices.Equal(out.Notes, want) {
		t.Errorf("notes = %q, want %q", out.Notes, want)
	}
	f.wantRoutine(active.ID, RoutineActive, "", true)
	f.wantRoutine(paused.ID, RoutinePaused, "", false)
	f.wantRoutine(failing.ID, RoutineAutoPaused, "failed 5 times", false)
	f.wantRoutine(before.ID, RoutineEnded, "its one time passed", false)
	f.wantRoutine(passed.ID, RoutineEnded, "its one time passed before the bot was brought back", false)
	f.wantRoutine(coming.ID, RoutineActive, "", true)
	if n := f.scalar(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND body = 'Keep an eye on the ferry.'`, b.ID); n != 1 {
		t.Errorf("%d of its messages, want 1", n)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_files WHERE bot_id = $1 AND content = 'The ferry leaves at nine.'`, b.ID); n != 1 {
		t.Errorf("%d of its files, want 1", n)
	}

	// again, now paused by the owner, and its routines as they are now
	pausedStatus := StatusPaused
	if _, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{Status: &pausedStatus}); err != nil {
		t.Fatal(err)
	}
	f.archive("scout")
	f.clock.Add(time.Minute)
	if out = f.unarchive(b.ID, ""); out.Bot.Status != StatusPaused || !out.Bot.Primary || len(out.Notes) != 0 {
		t.Errorf("the second time back = %+v", out)
	}
	f.wantRoutine(active.ID, RoutineActive, "", true)
	f.wantRoutine(paused.ID, RoutinePaused, "", false)
	f.wantRoutine(passed.ID, RoutineEnded, "its one time passed before the bot was brought back", false)
}

func TestUnarchiveNeverTakesThePrimaryTitle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	yes := true
	b := f.bot(f.ann, "scout")
	if _, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{Primary: &yes}); err != nil {
		t.Fatal(err)
	}
	f.archive("scout")
	sp := spec("chief")
	sp.Name, sp.Primary = "Keeper", true
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	out := f.unarchive(b.ID, "")
	if out.Bot.Primary || !slices.Equal(out.Notes, []string{"“Keeper” is the primary bot now, and stays it."}) {
		t.Errorf("back = %+v", out)
	}
	if n := f.scalar(`SELECT count(*) FROM bots WHERE is_primary AND slug = 'chief'`); n != 1 {
		t.Error("the new primary bot lost its title")
	}
}

func TestUnarchiveWithItsSlugTakenChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "scout")
	r := f.routineOf("scout", "Hourly", nil)
	f.archive("scout")
	sp := spec("scout")
	sp.Name = "New Scout"
	taker, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Minute)
	was := f.everything()
	_, err = f.s.Unarchive(f.ctx, f.ann, owner, b.ID, "")
	wantStatus(t, err, 409)
	if want := "“New Scout” has the short name scout now, so nothing was changed. Bring this bot back under another short name, or archive “New Scout” first."; err.Error() != want {
		t.Errorf("refusal = %q, want %q", err, want)
	}
	for _, slug := range []string{"Not a slug", "channels"} {
		if _, err := f.s.Unarchive(f.ctx, f.ann, owner, b.ID, slug); err == nil {
			t.Errorf("slug %q was taken", slug)
		}
	}
	if now := f.everything(); now != was {
		t.Errorf("a refusal changed something:\n%s\n\nwas\n%s", now, was)
	}
	out := f.unarchive(b.ID, "scout-2")
	if out.Bot.ID != b.ID || out.Bot.Slug != "scout-2" {
		t.Errorf("back = %+v", out.Bot)
	}
	f.wantRoutine(r.ID, RoutineActive, "", true)
	if live, err := f.s.Get(f.ctx, f.ann, "scout"); err != nil || live.ID != taker.ID {
		t.Errorf("scout is %+v, %v, want the live one", live, err)
	}
}

func TestUnarchiveFindsAnArchivedBotBySlugWhenOnlyOneFits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	first := f.bot(f.ann, "scout")
	f.archive("scout")
	f.clock.Add(time.Minute)
	second := f.bot(f.ann, "scout")
	f.archive("scout")
	_, err := f.s.Unarchive(f.ctx, f.ann, owner, "scout", "")
	wantStatus(t, err, 409)
	if !strings.Contains(err.Error(), first.ID) || !strings.Contains(err.Error(), second.ID) {
		t.Errorf("refusal %q names no ids", err)
	}
	if out := f.unarchive(first.ID, ""); out.Bot.ID != first.ID {
		t.Errorf("back = %+v", out.Bot)
	}
	_, err = f.s.Unarchive(f.ctx, f.bob, Owner("bob"), first.ID, "")
	wantStatus(t, err, 404)
	_, err = f.s.Unarchive(f.ctx, f.ann, owner, "nobody", "")
	wantStatus(t, err, 404)
}

// TestUnarchiveBotFromBeforeTheTable: nothing says what it was, so nothing is guessed.
func TestUnarchiveBotFromBeforeTheTable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	yes := true
	b := f.bot(f.ann, "scout")
	if _, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{Primary: &yes}); err != nil {
		t.Fatal(err)
	}
	r := f.routineOf("scout", "Hourly", nil)
	passed := f.routineOf("scout", "Passed", once(t0.Add(time.Hour)))
	f.archive("scout")
	f.exec(`DELETE FROM bot_archives`)
	f.clock.Add(2 * time.Hour)
	out := f.unarchive("scout", "")
	if out.Bot.Status != StatusActive || out.Bot.Primary {
		t.Errorf("back = %+v, want active and not primary", out.Bot)
	}
	want := []string{"It was archived before its state was kept, so it is active and not the primary bot, and 1 routine is paused: resume what you want.",
		"The one-time routine “Passed” stays ended: its time has passed."}
	if !slices.Equal(out.Notes, want) {
		t.Errorf("notes = %q, want %q", out.Notes, want)
	}
	f.wantRoutine(r.ID, RoutinePaused, "it ended with the archived bot: resume it if you want it", false)
	f.wantRoutine(passed.ID, RoutineEnded, "its one time passed before the bot was brought back", false)

	// archived again by code from before the table: the row of the first time says nothing of the second
	f.exec(`UPDATE bots SET status = 'archived', deleted_at = $2, updated_at = $2 WHERE id = $1`, b.ID, f.clock.Now().Add(time.Minute))
	f.clock.Add(time.Hour)
	if out = f.unarchive("scout", ""); len(out.Notes) != 1 || !strings.HasPrefix(out.Notes[0], "It was archived before") {
		t.Errorf("notes = %q", out.Notes)
	}
}

func TestUnarchiveLeavesTurnsGoalsAndAccessEnded(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "scout", "", "What is the ferry's platform?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CreateGoal(f.ctx, f.ann, owner, "scout", CreateGoalInput{Objective: "Watch the ferry for a week"}); err != nil {
		t.Fatal(err)
	}
	live, asked, over := f.token(f.ann, "input"), f.token(f.ann, "input"), f.token(f.ann, "input")
	f.exec(`UPDATE agent_approval_tokens SET bot_id = $1 WHERE id = ANY($2::uuid[])`, b.ID, []string{live, asked, over})
	f.exec(`UPDATE agent_approval_tokens SET expires_at = now() + interval '100 years' WHERE id = $1`, live)
	f.exec(`UPDATE agent_approval_tokens SET status = 'pending', scope = NULL, scope_value = NULL, actions = NULL, ttl_seconds = NULL, decided_at = NULL,
		expires_at = NULL, claimed_at = NULL, token_hash = NULL WHERE id = $1`, asked)
	f.clock.Add(2 * time.Hour) // over has expired
	f.archive("scout")
	f.clock.Add(time.Minute)
	out := f.unarchive("scout", "")
	if want := []string{"Its goals and its access must be given again."}; !slices.Equal(out.Notes, want) {
		t.Errorf("notes = %q, want %q", out.Notes, want)
	}
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND status = 'canceled'`, m.TurnID); n != 1 {
		t.Error("the canceled turn did not stay canceled")
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = $1 AND status <> 'canceled'`, b.ID); n != 0 {
		t.Errorf("%d turns woke up", n)
	}
	if n := len(f.commands("bot_turn_start")); n != 0 {
		t.Errorf("%d starts", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_goals WHERE bot_id = $1 AND status <> 'canceled'`, b.ID); n != 0 {
		t.Errorf("%d goals live", n)
	}
	if n := f.count(`SELECT count(*) FROM agent_approval_tokens WHERE id = $1 AND revoked_at IS NOT NULL OR id = $2 AND status = 'denied'`, live, asked); n != 2 {
		t.Errorf("%d of its tokens ended, want 2", n)
	}
	// what it is asked now, it answers
	now, err := f.s.PostMessage(f.ctx, f.ann, owner, "scout", "", "And now?")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND status = 'starting'`, now.TurnID); n != 1 {
		t.Error("a new message starts no turn")
	}
}

func TestUnarchiveTwiceAtOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "scout")
	r := f.routineOf("scout", "Hourly", nil)
	f.archive("scout")
	var wg sync.WaitGroup
	outs, errs := make([]Unarchived, 4), make([]error, 4)
	for i := range outs {
		wg.Go(func() { outs[i], errs[i] = f.s.Unarchive(f.ctx, f.ann, owner, b.ID, "") })
	}
	wg.Wait()
	first := 0
	for i := range outs {
		if errs[i] != nil || outs[i].Bot.ID != b.ID || outs[i].Bot.Status != StatusActive {
			t.Errorf("tap %d = %+v, %v", i, outs[i], errs[i])
		}
		if !outs[i].Already {
			first++
		}
	}
	if first != 1 {
		t.Errorf("%d taps brought it back, want 1", first)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_archives WHERE restored_at IS NOT NULL`); n != 1 {
		t.Errorf("%d restored rows, want 1", n)
	}
	f.wantRoutine(r.ID, RoutineActive, "", true)
}

// TestUnarchiveRacesForItsSlugAndTitle: a new bot taking both at the same moment never breaks either.
func TestUnarchiveRacesForItsSlugAndTitle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	yes := true
	b := f.bot(f.ann, "scout")
	if _, err := f.s.Update(f.ctx, f.ann, owner, "scout", Patch{Primary: &yes}); err != nil {
		t.Fatal(err)
	}
	f.archive("scout")
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	// not committed yet, so the checks before the update do not see it
	if _, err := tx.Exec(f.ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, is_primary) VALUES ($1, 'chief', 'Keeper', 'claude', 'm', 'claude', 'm', true)`, f.ann); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var out Unarchived
	go func() {
		var err error
		out, err = f.s.Unarchive(f.ctx, f.ann, owner, b.ID, "")
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for f.scalar(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("it never waited for the other bot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if out.Bot.Primary || !slices.Equal(out.Notes, []string{"“Keeper” is the primary bot now, and stays it."}) {
		t.Errorf("back = %+v", out)
	}
}

func TestUnarchiveNeedsItsOwnPermission(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "scout")
	f.archive("scout")
	was := f.everything()
	for _, actions := range [][]string{{"bot_delete"}, {"bot_edit", "create", "input"}} {
		_, err := f.s.Unarchive(f.ctx, f.ann, Actor{Name: "agent", Origin: OriginSystem, TokenID: f.token(f.ann, actions...)}, b.ID, "")
		wantStatus(t, err, 403)
	}
	if n := f.scalar(`SELECT count(*) FROM bots WHERE id = $1 AND deleted_at IS NOT NULL`, b.ID); n != 1 {
		t.Errorf("a refused agent brought it back; it was\n%s", was)
	}
	out, err := f.s.Unarchive(f.ctx, f.ann, Actor{Name: "agent", Origin: OriginSystem, TokenID: f.token(f.ann, "bot_unarchive")}, b.ID, "")
	if err != nil {
		t.Fatalf("back = %+v, %v", out, err)
	}
	if n := f.scalar(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND bot_id = $1 AND permission = 'bot_unarchive' AND result = 'done'`, b.ID); n != 1 {
		t.Errorf("%d recorded uses, want 1", n)
	}
}

// TestUnarchiveDropsAGateThatStillRan: its answer comes after the bot is back and wakes nothing.
func TestUnarchiveDropsAGateThatStillRan(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	gate := "check-mail"
	f.routineOf("scout", "Gated", func(in *RoutineSpec) { in.GateCommand = &gate })
	f.clock.Add(61 * time.Minute)
	f.pass()
	gates := f.commands("bot_gate_run")
	if len(gates) != 1 {
		t.Fatalf("%d gates run, want 1", len(gates))
	}
	f.archive("scout")
	f.unarchive("scout", "")
	f.finish(gates[0].ID, "succeeded", map[string]any{"exitCode": 0, "stdout": `{"wakeAgent":true}`}, "")
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = $1`, b.ID); n != 0 {
		t.Errorf("%d turns, want none", n)
	}
}

// TestUnarchiveIsNotToldOfARunThatEndedMeanwhile: a run it started for the owner that ended before it was
// back wakes it no more; one that ends after does.
func TestUnarchiveIsNotToldOfARunThatEndedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"ended while it was archived": false, "ended once it was back": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.onBot("scout", "Scout")
			m := f.post1("scout", owner, NewMessage{Text: "Fix the broken page"})
			f.does(m.TurnID, "agent-a", "A run is on it.")
			f.exec(`INSERT INTO workflows (id, account_id, name, description, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000aa', $1, 'Fix', '', 1, now(), now())`, f.ann)
			f.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, '00000000-0000-4000-8000-0000000000aa', 1, '{"steps":[]}', now())`, f.ann)
			f.exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
				VALUES ('00000000-0000-4000-8000-0000000000bb', $1, '00000000-0000-4000-8000-0000000000aa', 1, 'host-1', 'Fix the page', 'x', 0, 'running', now(), now())`, f.ann)
			f.exec(`INSERT INTO audit (grant_id, account_id, run_id, action, permission, at, actor_kind, turn_id)
				VALUES ($1, $2, '00000000-0000-4000-8000-0000000000bb', 'grant.use', 'launch', $3, 'bot_turn', $4)`, f.token(f.ann, "launch"), f.ann, f.clock.Now(), m.TurnID)
			ends := func() {
				f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $1`, f.clock.Now())
				f.clock.Add(time.Minute)
			}
			f.archive("scout")
			f.clock.Add(time.Minute)
			if !late {
				ends()
			}
			f.unarchive("scout", "")
			f.clock.Add(time.Minute)
			if late {
				ends()
			}
			f.pass()
			f.pass()
			want := 0
			if late {
				want = 1
			}
			if got := f.chat(b.BackgroundThreadID); len(got) != want {
				t.Errorf("its background was told %q, want %d", got, want)
			}
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = $1 AND thread_id = $2`, b.ID, b.BackgroundThreadID); n != want {
				t.Errorf("%d turns woke up, want %d", n, want)
			}
		})
	}
}

// TestUnarchiveIsNotWokenForWhatTheArchiveCanceled: its turn on something the owner asked was canceled as
// it was archived, with nothing told. That is over: neither it nor the owner hears of it once it is back.
func TestUnarchiveIsNotWokenForWhatTheArchiveCanceled(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3.")
	f.heard() // Chief's turn on Scout's answer waits to start
	turns := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = $1`, f.chief.ID)
	f.archive("chief")
	f.clock.Add(time.Minute)
	f.unarchive("chief", "")
	for range 3 {
		f.later(silentAfter)
	}
	f.want("back from the archive", 0, 0)
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = $1`, f.chief.ID); n != turns {
		t.Errorf("%d turns, want the %d from before", n, turns)
	}
}
