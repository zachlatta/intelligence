package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Which model a turn runs on: its session's while that can run, the bot's preferred one before its
// backup group, and never the one a retry avoids.

const (
	opus  = "claude/claude-opus-5-5"
	haiku = "claude/claude-haiku-5-5"
	gpt   = "codex/gpt-6"
	small = "codex/gpt-6-mini"
)

// modelsFixture has host-1 with a claude and a codex login in use and the group Frontier Models,
// which offers opus, gpt and small; what it ranks first is models.hosts.
type modelsFixture struct {
	*engineFixture
	models *fakeModels
	group  string
	agents int
}

func newModelsFixture(t *testing.T) *modelsFixture {
	t.Helper()
	f := &modelsFixture{engineFixture: newEngineFixture(t)}
	f.catalog("host-1")
	f.login("host-1", "claude", "one", 60)
	f.login("host-1", "codex", "one", 60)
	f.group = f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")
	for i, route := range []string{opus, gpt, small} {
		provider, model, _ := strings.Cut(route, "/")
		f.exec(`INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window)
			VALUES ($1, $2, $3, $4, $5, 'medium', 'one', '7d')`, f.ann, f.group, i, provider, model)
	}
	f.models = &fakeModels{t: t, hosts: map[string]workflow.ModelChoice{}}
	f.e.Models = f.models
	f.ranks(opus)
	return f
}

// catalog has host report every model of these tests.
func (f *engineFixture) catalog(host string) {
	f.t.Helper()
	f.exec(`UPDATE hosts SET providers = $2 WHERE name = $1`, host, json.RawMessage(`[
		{"name": "claude", "available": true, "models": [{"id": "claude-opus-5-5"}, {"id": "claude-haiku-5-5"}]},
		{"name": "codex", "available": true, "models": [{"id": "gpt-6"}, {"id": "gpt-6-mini"}]}]`))
}

// login has host use a provider's login whose week has left percent left.
func (f *engineFixture) login(host, provider, login string, left float64) {
	f.t.Helper()
	f.exec(`INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ($1, $2, now(), now()) ON CONFLICT DO NOTHING`, provider, login)
	f.exec(`INSERT INTO usage_sources (host, provider, account, ok, received_at, auth_source) VALUES ($1, $2, $3, true, now(), 'broker')`, host, provider, login)
	f.left(provider, login, "7d", left)
}

// left sets what is left of a login's quota window.
func (f *engineFixture) left(provider, login, window string, left float64) {
	f.t.Helper()
	f.exec(`DELETE FROM usage_readings WHERE provider = $1 AND account = $2 AND window_id = $3`, provider, login, window)
	f.exec(`INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ($1, $2, $3, 604800, $4, now() + interval '1 day', now(), now())`, provider, login, window, 100-left)
}

// ranks has the group suggest route on every host.
func (f *modelsFixture) ranks(route string, hosts ...string) {
	if len(hosts) == 0 {
		hosts = []string{"host-1"}
	}
	provider, model, _ := strings.Cut(route, "/")
	for _, h := range hosts {
		f.models.hosts[h] = choice(provider, model, "medium")
	}
}

// began is a started turn: what it runs on, the agent it goes on with, and what it is the backup for.
type began struct{ route, thinking, reuse, backupFor, host string }

func (f *modelsFixture) began(turn string) began {
	f.t.Helper()
	host, a := f.startedOn(turn)
	tu, extra := f.turn(turn)
	if tu.Provider != a.Provider || tu.Model != a.Model {
		f.t.Fatalf("turn records %s/%s, its host got %s/%s", tu.Provider, tu.Model, a.Provider, a.Model)
	}
	backup, _ := extra["backup_for"].(string)
	return began{a.Provider + "/" + a.Model, a.Thinking, a.ReuseAgentID, backup, host}
}

// ended ends the turn at work, leaving its agent warm, and returns that agent.
func (f *modelsFixture) ended() string {
	f.t.Helper()
	f.agents++
	agent := "agent-" + string(rune('0'+f.agents))
	f.startAgent(agent)
	f.clock.Add(time.Minute)
	return agent
}

// chat has the owner say something in the bot's thread, "" for its main one, and starts its turn.
func (f *modelsFixture) chat(slug, thread string) began {
	f.t.Helper()
	id := f.say(slug, thread, "Hi")
	f.pass()
	return f.began(id)
}

func (f *modelsFixture) create(sp Spec) Bot {
	f.t.Helper()
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// preferring is a bot that prefers opus, with the group as its backup, for chat and for routines.
func (f *modelsFixture) preferring(slug string) Bot {
	f.t.Helper()
	return f.create(Spec{Slug: slug, Name: "Chief", Provider: "claude", Model: "claude-opus-5-5", Thinking: "xhigh", ModelGroup: f.group, PreferModel: true})
}

func (f *modelsFixture) want(what string, got, want began) {
	f.t.Helper()
	if want.host == "" {
		want.host = "host-1"
	}
	if want.thinking == "" {
		want.thinking = "medium"
	}
	if got != want {
		f.t.Fatalf("%s: started %+v, want %+v", what, got, want)
	}
}

func TestAChatKeepsItsModelWhateverItsGroupRanksFirstNow(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	f.want("first turn", f.chat("chief", ""), began{route: opus})
	agent := f.ended()
	f.ranks(gpt)
	for _, what := range []string{"second turn", "third turn"} {
		f.want(what, f.chat("chief", ""), began{route: opus, reuse: agent})
		f.startAgent(agent)
		f.clock.Add(time.Minute)
	}
	if len(f.models.asked) != 1 {
		t.Fatalf("the group was asked %d times, want once", len(f.models.asked))
	}
	f.want("a new thread", f.chat("chief", f.thread("chief", "Aside")), began{route: gpt})
}

// A turn that failed or was stopped does not make its thread a new one.
func TestAThreadKeepsTheModelOfATurnThatDidNotSucceed(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TurnFailed, TurnCanceled} {
		f := newModelsFixture(t)
		f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
		f.chat("chief", "")
		f.ended()
		f.exec(`UPDATE bot_turns SET status = $1`, status)
		f.ranks(gpt)
		f.want("after a "+status+" turn", f.chat("chief", ""), began{route: opus})
	}
}

func TestAChatChoosesAgainOnlyWhenItsModelCannotRunOrItsSettingsChange(t *testing.T) {
	t.Parallel()
	patch := func(p Patch) func(f *modelsFixture) {
		return func(f *modelsFixture) {
			f.t.Helper()
			if _, err := f.s.Update(f.ctx, f.ann, owner, "chief", p); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	sql := func(q string) func(f *modelsFixture) { return func(f *modelsFixture) { f.t.Helper(); f.exec(q) } }
	for name, c := range map[string]struct {
		change func(f *modelsFixture)
		again  bool
	}{
		"over the group's reserve":           {func(f *modelsFixture) { f.left("claude", "one", "7d", 6) }, false},
		"at the group's reserve":             {func(f *modelsFixture) { f.left("claude", "one", "7d", 5) }, true},
		"at the reserve of a shorter window": {func(f *modelsFixture) { f.left("claude", "one", "5h", 4) }, true},
		"at the reserve, second login over it": {func(f *modelsFixture) {
			f.left("claude", "one", "7d", 4)
			f.login("host-1", "claude", "two", 10)
		}, false},
		"both logins at the reserve": {func(f *modelsFixture) {
			f.left("claude", "one", "7d", 4)
			f.login("host-1", "claude", "two", 3)
		}, true},
		"out of quota": {func(f *modelsFixture) { f.left("claude", "one", "7d", 0) }, true},
		"out of quota, second login has some": {func(f *modelsFixture) {
			f.left("claude", "one", "7d", 0)
			f.login("host-1", "claude", "two", 10)
		}, false},
		"another model's pool is out": {func(f *modelsFixture) { f.left("claude", "one", "fable/7d", 0) }, false},
		"its own pool is out":         {func(f *modelsFixture) { f.left("claude", "one", "opus/7d", 0) }, true},
		"signed out": {sql(`INSERT INTO login_incidents (host, provider, login, reason, source, opened_at, last_seen_at)
			VALUES ('host-1', 'claude', 'one', 'login_expired', 'meter', now(), now())`), true},
		"no login known":              {sql(`DELETE FROM usage_sources WHERE provider = 'claude'`), false},
		"the host lost the model":     {sql(`UPDATE hosts SET providers = providers - 0`), true},
		"the provider is unavailable": {sql(`UPDATE hosts SET providers = jsonb_set(providers, '{0,available}', 'false')`), true},
		"the provider is disabled": {sql(`INSERT INTO settings (scope, key, value) VALUES ('provider', 'claude', '{"enabled": false}')
			ON CONFLICT (account_id, scope, key) DO UPDATE SET value = excluded.value`), true},
		"the group dropped it":     {sql(`DELETE FROM model_group_members WHERE provider = 'claude'`), true},
		"the group turned it off":  {sql(`UPDATE model_group_members SET enabled = false WHERE provider = 'claude'`), true},
		"new fixed model":          {patch(Patch{Provider: str("claude"), Model: str("claude-haiku-5-5")}), true},
		"new background model":     {patch(Patch{BGProvider: str("claude"), BGModel: str("claude-haiku-5-5")}), false},
		"new name":                 {patch(Patch{Name: str("Boss")}), false},
		"the same model set again": {patch(Patch{ModelGroup: str("Frontier Models")}), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newModelsFixture(t)
			f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
			f.chat("chief", "")
			agent := f.ended()
			f.ranks(gpt)
			c.change(f)
			want := began{route: opus, reuse: agent}
			if c.again {
				want = began{route: gpt}
			}
			f.want("next turn", f.chat("chief", ""), want)
		})
	}
}

// Used-up quota is used up until its window resets, also when nothing has read the meter since.
func TestAUsedUpLoginStaysSoUntilItsReset(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.preferring("chief")
	f.left("claude", "one", "7d", 0)
	f.exec(`UPDATE usage_readings SET first_observed = now() - interval '3 hours', last_observed = now() - interval '2 hours'`)
	f.ranks(gpt)
	f.want("before the reset", f.chat("chief", ""), began{route: gpt, backupFor: opus})
	f.ended()
	f.exec(`UPDATE usage_readings SET resets_at = now() - interval '1 minute'`)
	f.want("after it", f.chat("chief", ""), began{route: opus, thinking: "xhigh"})
}

func TestARoutineKeepsItsModelOnlyWhileItCarriesOnInOneSession(t *testing.T) {
	t.Parallel()
	for name, isolated := range map[string]bool{"isolated": true, "carries on": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newModelsFixture(t)
			f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
			r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."), Every: str("24h"), IsolatedSession: &isolated})
			if err != nil {
				t.Fatal(err)
			}
			run := func() began {
				t.Helper()
				if _, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
					t.Fatal(err)
				}
				f.pass()
				return f.began(f.routineTurn(r.ID))
			}
			f.want("first run", run(), began{route: opus})
			agent := f.ended()
			f.ranks(gpt)
			want := began{route: opus, reuse: agent}
			if isolated {
				want = began{route: gpt}
			}
			f.want("second run", run(), want)
		})
	}
}

func TestAGoalKeepsItsModelFromRoundToRound(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	b := f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Objective: "Sort the example shelf"})
	if err != nil {
		t.Fatal(err)
	}
	first := f.runGoalTurnToEnd(b.ID, func(id string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", id, CheckpointInput{GoalID: g.ID, Decision: "continue", Progress: "Half done"}); err != nil {
			t.Fatal(err)
		}
	}, "")
	f.ranks(gpt)
	f.clock.Add(time.Minute)
	f.pass()
	var second string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE goal_id = $1 AND goal_round = 2`, g.ID).Scan(&second); err != nil {
		t.Fatal(err)
	}
	f.want("second round", f.began(second), began{route: opus, reuse: first.AgentID})
}

func TestAPreferredModelRunsWheneverItCanAndTheGroupOnlyWhenItCannot(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.login("host-1", "claude", "two", 40)
	f.preferring("chief")
	f.ranks(gpt)
	preferred := began{route: opus, thinking: "xhigh"}

	f.want("first turn", f.chat("chief", ""), preferred)
	preferred.reuse = f.ended()
	f.left("claude", "one", "7d", 0)
	f.want("one login of two used up", f.chat("chief", ""), preferred)
	f.startAgent(preferred.reuse)
	f.clock.Add(time.Minute)
	if len(f.models.asked) != 0 {
		t.Fatalf("the backup group was asked: %+v", f.models.asked)
	}

	f.left("claude", "two", "7d", 0)
	f.want("both used up", f.chat("chief", ""), began{route: gpt, backupFor: opus})
	_, extra := f.turn(f.lastTurn())
	if extra["model_group_id"] != f.group || extra["model_suggestion_id"] == nil {
		t.Fatalf("backup turn's group and suggestion: %v %v", extra["model_group_id"], extra["model_suggestion_id"])
	}
	agent := f.ended()
	f.ranks(small)
	f.want("still used up: the backup it is on", f.chat("chief", ""), began{route: gpt, backupFor: opus, reuse: agent})
	f.startAgent(agent)
	f.clock.Add(time.Minute)

	f.left("claude", "two", "7d", 90)
	f.want("quota back", f.chat("chief", ""), began{route: opus, thinking: "xhigh"})
	if _, extra := f.turn(f.lastTurn()); extra["model_group_id"] != nil {
		t.Fatalf("a preferred turn names the group: %v", extra["model_group_id"])
	}
}

func (f *modelsFixture) lastTurn() string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns ORDER BY created_at DESC LIMIT 1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// The background model has a preference of its own.
func TestAPreferredBackgroundModel(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	b := f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group, BGProvider: "claude", BGModel: "claude-haiku-5-5", BGThinking: "low", BGModelGroup: f.group, BGPreferModel: true})
	if b.PreferModel || !b.BGPreferModel {
		t.Fatalf("bot = %+v", b)
	}
	f.ranks(gpt)
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."), Every: str("24h")})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []began{{route: haiku, thinking: "low"}, {route: gpt, backupFor: haiku}} {
		if _, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.want("routine", f.began(f.routineTurn(r.ID)), want)
		f.ended()
		f.left("claude", "one", "7d", 0)
	}
	f.want("chat asks its group first", f.chat("chief", ""), began{route: gpt})
}

// A group with nothing to offer either leaves the preferred model, which is then no backup.
func TestAPreferredModelIsTheLastResortToo(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.preferring("chief")
	f.left("claude", "one", "7d", 0)
	f.models.hosts["host-1"] = workflow.ModelChoice{Message: "No eligible model."}
	f.want("nothing left", f.chat("chief", ""), began{route: opus, thinking: "xhigh"})
}

// A bot that asks its group first says so when it falls back to its fixed model, and stays there.
func TestAGroupFirstBotOnItsFallback(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group, Provider: "claude", Model: "claude-haiku-5-5", Thinking: "low"})
	f.models.hosts["host-1"] = workflow.ModelChoice{Message: "No eligible model."}
	want := began{route: haiku, thinking: "low", backupFor: "Frontier Models"}
	f.want("nothing eligible", f.chat("chief", ""), want)
	want.reuse = f.ended()
	f.ranks(gpt)
	f.want("the group has one again", f.chat("chief", ""), want)
}

// failsWith has the turn at work end in its provider's error, and starts its retry.
func (f *modelsFixture) failsWith(text string) began {
	f.t.Helper()
	f.agents++
	agent := "agent-" + string(rune('0'+f.agents))
	failed := f.lastTurn()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: agent}, "")
	f.agent(agent, "idle", 100, text)
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	f.exec(`UPDATE bot_turns SET collected_at = $1 WHERE status = 'failed'`, f.clock.Now())
	f.pass()
	var retry string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1`, failed).Scan(&retry); err != nil {
		f.t.Fatal(err)
	}
	return f.began(retry)
}

func TestARetryAvoidsTheModelThatFailed(t *testing.T) {
	t.Parallel()
	const overloaded = "API Error: 529 Overloaded"

	t.Run("a group", func(t *testing.T) {
		t.Parallel()
		f := newModelsFixture(t)
		f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
		f.chat("chief", "")
		f.ended()
		f.chat("chief", "")
		f.ranks(gpt)
		f.want("the retry", f.failsWith(overloaded), began{route: gpt})
		if last := f.models.asked[len(f.models.asked)-1]; len(last.Exclude) != 1 || last.Exclude[0] != opus {
			t.Fatalf("asked %+v", last)
		}
		agent := f.ended()
		f.ranks(small)
		f.want("the turn after it", f.chat("chief", ""), began{route: gpt, reuse: agent})
	})
	t.Run("a preferred model", func(t *testing.T) {
		t.Parallel()
		f := newModelsFixture(t)
		f.preferring("chief")
		f.ranks(gpt)
		f.chat("chief", "")
		f.want("the retry", f.failsWith(overloaded), began{route: gpt, backupFor: opus})
		if last := f.models.asked[len(f.models.asked)-1]; len(last.Exclude) != 1 || last.Exclude[0] != opus {
			t.Fatalf("asked %+v", last)
		}
		f.ended()
		f.want("the turn after it", f.chat("chief", ""), began{route: opus, thinking: "xhigh"})
	})
}

// roaming moves the fixture's bots to always-on-b and always-on-c, with a laptop that comes and goes.
func (f *modelsFixture) roaming() {
	f.t.Helper()
	f.exec(`UPDATE hosts SET archived_at = now()`)
	for _, h := range []string{"a-laptop", "always-on-b", "always-on-c"} {
		f.host(f.ann, h)
		f.catalog(h)
	}
	f.comesAndGoes("a-laptop")
	f.ranks(gpt, "a-laptop", "always-on-b", "always-on-c")
}

func TestAHostIsChosenForThePreferredModelFirst(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.roaming()
	f.preferring("chief")
	noClaude := `UPDATE hosts SET providers = providers - 0 WHERE name = $1`
	f.exec(noClaude, "always-on-b")
	f.want("only always-on-c has it", f.chat("chief", ""), began{route: opus, thinking: "xhigh", host: "always-on-c"})
	f.ended()

	// Only the laptop has it now: it sleeps under its work, so the backup runs, where the bot was.
	f.exec(noClaude, "always-on-c")
	f.want("only the laptop has it", f.chat("chief", ""), began{route: gpt, backupFor: opus, host: "always-on-c"})
}

func TestAChatThatMovesHostKeepsItsModel(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.roaming()
	f.ranks(opus, "always-on-b")
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	f.want("first turn", f.chat("chief", ""), began{route: opus, host: "always-on-b"})
	f.ended()
	f.exec(`UPDATE hosts SET lifecycle = 'draining' WHERE name = 'always-on-b'`)
	f.want("its host is draining", f.chat("chief", ""), began{route: opus, host: "always-on-c"})
}

// A retry goes to another host for another model before it runs the one that failed again.
func TestARetryMovesHostRatherThanRunTheModelThatFailed(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.roaming()
	f.preferring("chief")
	f.chat("chief", "")
	failed := f.lastTurn()
	f.ended()
	f.models.hosts["always-on-b"] = workflow.ModelChoice{Message: "No eligible model."}
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, created_by, created_at, retry_of_turn_id, exclude_model)
		SELECT account_id, bot_id, thread_id, lane_id, kind, created_by, $2, id, $3 FROM bot_turns WHERE id = $1`, failed, f.clock.Now(), opus)
	f.pass()
	f.want("the retry", f.began(f.lastTurn()), began{route: gpt, backupFor: opus, host: "always-on-c"})

	f.ended()
	f.models.hosts["always-on-c"] = workflow.ModelChoice{Message: "No eligible model."}
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, created_by, created_at, retry_of_turn_id, exclude_model)
		SELECT account_id, bot_id, thread_id, lane_id, kind, created_by, $2, id, $3 FROM bot_turns WHERE id = $1`, failed, f.clock.Now(), opus)
	f.exec(`UPDATE bot_turns SET agent_id = '' WHERE provider = 'codex'`)
	f.pass()
	f.want("no other model anywhere", f.began(f.lastTurn()), began{route: opus, thinking: "xhigh", host: "always-on-b"})
}

func TestAContainerBotsPreferredModel(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.e.Container = ContainerLauncher{}
	f.containerHost(f.ann, "box-1")
	f.publishImage()
	f.catalog("box-1")
	f.ranks(gpt, "box-1")
	f.preferring("chief")
	f.exec(`UPDATE bots SET runtime = 'container'`)
	f.want("it can run", f.chat("chief", ""), began{route: opus, thinking: "xhigh", host: "box-1"})
	f.ended()
	f.exec(`UPDATE hosts SET providers = providers - 0`)
	f.want("it cannot", f.chat("chief", ""), began{route: gpt, backupFor: opus, host: "box-1"})
}

// A preference needs both a fixed model and a group; dropping the group drops it. A bot has none
// unless it is given one.
func TestPreferredModelSettings(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	yes, none := true, ""
	b := f.preferring("chief")
	if !b.PreferModel || !b.BGPreferModel || b.BGModel != "claude-opus-5-5" || b.BGModelGroupID != f.group {
		t.Fatalf("a background left empty follows the foreground: %+v", b)
	}
	if b := f.bot(f.ann, "plain"); b.PreferModel || b.BGPreferModel {
		t.Fatalf("plain bot = %+v", b)
	}
	_, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: "x", Name: "X", ModelGroup: f.group, PreferModel: true})
	wantBad(t, err, "preferModel needs")
	_, err = f.s.Update(f.ctx, f.ann, owner, "plain", Patch{PreferModel: &yes})
	wantBad(t, err, "preferModel needs")
	_, err = f.s.Update(f.ctx, f.ann, owner, "plain", Patch{BGPreferModel: &yes})
	wantBad(t, err, "bgPreferModel needs")
	b, err = f.s.Update(f.ctx, f.ann, owner, "plain", Patch{ModelGroup: &f.group, PreferModel: &yes})
	if err != nil || !b.PreferModel || b.BGPreferModel {
		t.Fatalf("plain = %+v (%v)", b, err)
	}
	b, err = f.s.Update(f.ctx, f.ann, owner, "plain", Patch{ModelGroup: &none})
	if err != nil || b.PreferModel || b.ModelGroupID != "" {
		t.Fatalf("without its group = %+v (%v)", b, err)
	}
}

// A host whose provider goes through the gateway has every enabled broker login of the account: the
// preferred model runs while any of them has quota and is signed in.
func TestAPreferredModelRunsOnAnyGatewayLogin(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.exec(`DELETE FROM usage_sources WHERE provider = 'claude'`)
	f.exec(`INSERT INTO usage_sources (host, provider, account, ok, received_at, gateway) VALUES ('host-1', 'claude', '', true, now(), true)`)
	for _, login := range []string{"one", "two"} {
		f.exec(`INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('claude', $1, now(), now()) ON CONFLICT DO NOTHING`, login)
		f.exec(`INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
			VALUES ($1, 'claude', $2, '', now() + interval '1 hour', now(), now())`, f.ann, login)
		f.left("claude", login, "7d", 60)
	}
	f.preferring("chief")
	f.ranks(gpt)
	next := func(what, route, backupFor string) {
		t.Helper()
		got := f.chat("chief", "")
		if got.route != route || got.backupFor != backupFor {
			t.Fatalf("%s: started %+v, want %s for %q", what, got, route, backupFor)
		}
		f.ended()
	}
	next("both logins", opus, "")
	f.left("claude", "one", "7d", 0)
	next("one is out of quota", opus, "")
	f.exec(`UPDATE broker_provider_logins SET status = 'needs_enroll' WHERE login = 'two'`)
	next("and the other signed out", gpt, opus)
	f.exec(`UPDATE broker_provider_logins SET status = 'active' WHERE login = 'two'`)
	next("signed in again", opus, "")
	f.exec(`UPDATE broker_provider_logins SET enabled = false WHERE login = 'two'`)
	next("and disabled", gpt, opus)
	// A connected host's late usage read does not hide which logins its gateway has.
	f.exec(`UPDATE usage_sources SET received_at = now() - interval '3 hours' WHERE host = 'host-1' AND provider = 'claude'`)
	f.exec(`UPDATE hosts SET connected = true WHERE name = 'host-1'`)
	next("and the host's usage read is late", gpt, opus)
}

// What a group keeps back for others is not a kept session's to use up: at the group's reserve the
// bot asks the group once, and stays on what it gives, also when the first model has quota again.
func TestAKeptGroupModelStopsAtTheGroupsReserve(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	f.chat("chief", "")
	f.ended()
	f.left("claude", "one", "7d", 4)
	f.ranks(gpt)
	f.want("at the reserve", f.chat("chief", ""), began{route: gpt})
	agent := f.ended()
	f.ranks(small)
	for _, left := range []float64{4, 90} {
		f.left("claude", "one", "7d", left)
		f.want("after it", f.chat("chief", ""), began{route: gpt, reuse: agent})
		f.startAgent(agent)
		f.clock.Add(time.Minute)
	}
	if len(f.models.asked) != 2 {
		t.Fatalf("the group was asked %d times, want twice: at the start, and at the reserve", len(f.models.asked))
	}
}

// A preferred model is the bot's own choice: it runs into the group's reserve, down to 1%. The backup
// the group gives keeps to the reserve.
func TestAPreferredModelRunsBelowTheGroupsReserve(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.preferring("chief")
	f.ranks(gpt)
	reuse := ""
	for _, left := range []float64{60, 4, 1} {
		f.left("claude", "one", "7d", left)
		f.want("preferred", f.chat("chief", ""), began{route: opus, thinking: "xhigh", reuse: reuse})
		if reuse == "" {
			reuse = f.ended()
		} else {
			f.startAgent(reuse)
			f.clock.Add(time.Minute)
		}
	}
	if len(f.models.asked) != 0 {
		t.Fatalf("the backup group was asked: %+v", f.models.asked)
	}
	f.left("claude", "one", "7d", 0.5)
	f.want("under 1%", f.chat("chief", ""), began{route: gpt, backupFor: opus})
	f.ended()
	f.left("codex", "one", "7d", 4)
	f.ranks(small)
	f.want("the backup at the reserve", f.chat("chief", ""), began{route: small, backupFor: opus})
}

// The group's candidates and a kept model read one reserve, model_group_reserve_pct().
func TestOneReserveForAGroupAndTheModelsKeptFromIt(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	f.chat("chief", "")
	f.ended()
	f.ranks(gpt)
	f.left("claude", "one", "7d", 15)
	f.exec(`UPDATE model_group_members SET thinking = ''`)
	reason := func() (s string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT reason FROM model_group_candidates WHERE host = 'host-1' AND provider = 'claude'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := reason(); got == "Quota reserve" {
		t.Fatal("15% left is in the reserve already")
	}
	f.exec(`CREATE OR REPLACE FUNCTION model_group_reserve_pct() RETURNS double precision LANGUAGE sql IMMUTABLE AS 'SELECT 20::double precision'`)
	if got := reason(); got != "Quota reserve" {
		t.Fatalf("the group's candidate at a 20%% reserve: %q", got)
	}
	f.want("the kept model at the same reserve", f.chat("chief", ""), began{route: gpt})
}

func TestPlanLimitKeptAndManualModels(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	f.chat("chief", "")
	f.ended()
	f.ranks(gpt)
	f.exec(`INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES($1,'claude','one','USD',40)`, f.ann)
	f.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','claude','one',now(),now())`)
	f.want("login at custom limit", f.chat("chief", ""), began{route: gpt})
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	engine := workflow.NewEngine(f.d.Owner, time.Now)
	if _, err := tx.Exec(f.ctx, `INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude','two',now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at,auth_source) VALUES('host-1','claude','two',true,now(),'broker');
 INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at) VALUES('host-1','claude','two','login_expired','meter',now(),now())`); err != nil {
		t.Fatal(err)
	}
	if hosts, err := workflow.HostsWithModel(f.ctx, tx, []string{"host-1"}, "claude", "claude-haiku-5-5"); err != nil || len(hosts) != 0 {
		t.Errorf("fixed model would use capped plan: %v, %v", hosts, err)
	}
	if _, err := engine.ValidateManualModelOverride(f.ctx, tx, f.ann, "host-1", "claude", "claude-haiku-5-5"); err == nil || !strings.Contains(err.Error(), "out of quota") {
		t.Fatalf("ungrouped override: %v", err)
	}
	if _, err := tx.Exec(f.ctx, `UPDATE usage_readings SET window_id='fable/7d' WHERE provider='claude'`); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.ValidateManualModelOverride(f.ctx, tx, f.ann, "host-1", "claude", "claude-haiku-5-5"); err != nil {
		t.Fatalf("unrelated pool blocked override: %v", err)
	}
}

func TestPlanLimitStaleLocal(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.exec(`UPDATE usage_sources SET auth_source='claude_cli',received_at=now()-interval '16 minutes' WHERE provider='claude'`)
	f.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','claude','one',now()-interval '16 minutes',now()-interval '16 minutes')`)
	f.exec(`INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES($1,'claude','one','USD',0)`, f.ann)
	check := func(allowed bool) {
		t.Helper()
		tx, err := f.d.Owner.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, err = workflow.NewEngine(f.d.Owner, time.Now).ValidateManualModelOverride(f.ctx, tx, f.ann, "host-1", "claude", "claude-haiku-5-5")
		if (err == nil) != allowed {
			t.Errorf("manual override allowed=%v, got %v", allowed, err)
		}
	}
	check(false)
	f.login("host-1", "claude", "two", 90)
	f.exec(`UPDATE usage_sources SET auth_source='claude_cli' WHERE provider='claude'`)
	check(false) // A standby is not a switch.
	f.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','claude','two',now(),now())`)
	check(true)
}

func TestPlanLimitPinnedBot(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"fixed", "warm", "fallback", "no suggester"} {
		t.Run(mode, func(t *testing.T) {
			f := newModelsFixture(t)
			sp := Spec{Slug: "chief", Name: "Chief", Host: "host-1", Provider: "claude", Model: "claude-haiku-5-5"}
			if mode == "fallback" || mode == "no suggester" {
				sp.ModelGroup = f.group
				f.models.hosts["host-1"] = workflow.ModelChoice{Message: "No eligible model"}
				if mode == "no suggester" {
					f.e.Models = nil
				}
			}
			f.create(sp)
			f.exec(`UPDATE usage_sources SET auth_source='claude_cli' WHERE provider='claude'`)
			f.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','claude','one',now(),now())`)
			f.exec(`INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES($1,'claude','one','USD',41)`, f.ann)
			if mode != "fixed" {
				if got := f.chat("chief", ""); got.route != haiku {
					t.Fatal(got)
				}
				f.ended()
			}
			f.exec("UPDATE plan_fees SET limit_pct=30")
			id := f.say("chief", "", "Hello")
			f.pass()
			tu, _ := f.turn(id)
			if tu.Status == TurnStarting {
				t.Error("started on a capped login")
			}
		})
	}
}
