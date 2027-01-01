package bot

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Where a bot with no host of its own runs: an always-on connected host that can run its model.

const (
	groupBot = "grouped"
	fixedBot = "fixed"
)

// placed is a fixture whose account has always-on-b and always-on-c, and a-laptop, which comes and
// goes and sorts first, with a bot on a model group and one on a fixed model.
func placed(t *testing.T) (*engineFixture, *fakeModels) {
	t.Helper()
	f := newEngineFixture(t)
	f.exec(`UPDATE hosts SET archived_at = now() WHERE name = 'host-1'`)
	for _, h := range []string{"a-laptop", "always-on-b", "always-on-c"} {
		f.host(f.ann, h)
	}
	f.comesAndGoes("a-laptop")
	models := &fakeModels{t: t, hosts: map[string]workflow.ModelChoice{}}
	for _, h := range []string{"a-laptop", "always-on-b", "always-on-c"} {
		models.hosts[h] = choice("claude", "claude-opus-5-5", "high")
	}
	f.e.Models = models
	g := f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")
	if _, err := f.s.Create(f.ctx, f.ann, owner, Spec{Slug: groupBot, Name: "Grouped", ModelGroup: g}); err != nil {
		t.Fatal(err)
	}
	f.bot(f.ann, fixedBot)
	return f, models
}

func (f *engineFixture) comesAndGoes(host string) {
	f.t.Helper()
	f.exec(`UPDATE hosts SET intermittent = true WHERE name = $1`, host)
}

// cannotRun leaves host with no model of either bot's.
func (f *engineFixture) cannotRun(models *fakeModels, host string) {
	f.t.Helper()
	models.hosts[host] = workflow.ModelChoice{Message: "No eligible model in frontier_models_model on " + host + ": Quota reserve."}
	f.exec(`UPDATE hosts SET providers = '[{"name": "codex", "available": true, "models": [{"id": "gpt-6"}]}]' WHERE name = $1`, host)
}

// startedOn is the newest start of turn id: its host and arguments.
func (f *engineFixture) startedOn(id string) (string, hostclient.BotTurnStartArgs) {
	f.t.Helper()
	cs := f.commands(hostclient.BotTurnStartKind)
	for i := len(cs) - 1; i >= 0; i-- {
		if a := startArgs(f.t, cs[i]); a.TurnID == id {
			return cs[i].Host, a
		}
	}
	turn, _ := f.turn(id)
	f.t.Fatalf("turn did not start: %+v", turn)
	return "", hostclient.BotTurnStartArgs{}
}

// warm has the bot's turn id, which started on host, end with agent-1 left there.
func (f *engineFixture) warm(id string) {
	f.t.Helper()
	f.startAgent("agent-1")
	if turn, _ := f.turn(id); turn.Status != TurnSucceeded {
		f.t.Fatalf("first turn = %+v", turn)
	}
}

func eachBot(t *testing.T, fn func(t *testing.T, f *engineFixture, models *fakeModels, slug string)) {
	for _, slug := range []string{groupBot, fixedBot} {
		t.Run(slug, func(t *testing.T) {
			t.Parallel()
			f, models := placed(t)
			fn(t, f, models, slug)
		})
	}
}

func TestANewBotStartsOnAnAlwaysOnHostThatCanRunItsModel(t *testing.T) {
	t.Parallel()
	eachBot(t, func(t *testing.T, f *engineFixture, models *fakeModels, slug string) {
		f.cannotRun(models, "always-on-b")
		m := f.post(slug, "Hi")
		f.pass()
		if host, a := f.startedOn(m.TurnID); host != "always-on-c" || a.Provider != "claude" || a.Model != "claude-opus-5-5" {
			t.Fatalf("started on %s: %s/%s", host, a.Provider, a.Model)
		}
		for _, r := range models.asked {
			if r.Host == "a-laptop" {
				t.Fatal("the group was asked for a host that comes and goes")
			}
		}
		// Only the start that was made leaves a suggestion.
		want := 0
		if slug == groupBot {
			want = 1
		}
		if n := f.count(`SELECT count(*) FROM workflow_model_suggestions`); n != want ||
			f.count(`SELECT count(*) FROM workflow_model_suggestions WHERE host = 'always-on-c'`) != want {
			t.Fatalf("%d suggestions recorded, want %d, on always-on-c", n, want)
		}
		if _, extra := f.turn(m.TurnID); (extra["model_suggestion_id"] != nil) != (slug == groupBot) {
			t.Fatalf("turn's suggestion = %v", extra["model_suggestion_id"])
		}
	})
}

func TestABotStaysWithItsWarmAgentWhileItsHostCanRunIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(f *engineFixture, models *fakeModels)
		host   string
	}{
		"it can":             {func(*engineFixture, *fakeModels) {}, "always-on-c"},
		"it comes and goes":  {func(f *engineFixture, _ *fakeModels) { f.comesAndGoes("always-on-c") }, "always-on-b"},
		"it lacks the model": {func(f *engineFixture, models *fakeModels) { f.cannotRun(models, "always-on-c") }, "always-on-b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachBot(t, func(t *testing.T, f *engineFixture, models *fakeModels, slug string) {
				f.exec(`UPDATE hosts SET lifecycle = 'draining' WHERE name = 'always-on-b'`)
				m := f.post(slug, "Hi")
				f.pass()
				if host, _ := f.startedOn(m.TurnID); host != "always-on-c" {
					t.Fatalf("first start on %s", host)
				}
				f.warm(m.TurnID)
				f.exec(`UPDATE hosts SET lifecycle = 'ready'`)
				c.change(f, models)

				m = f.post(slug, "Again")
				f.pass()
				reuse := ""
				if c.host == "always-on-c" {
					reuse = "agent-1"
				}
				if host, a := f.startedOn(m.TurnID); host != c.host || a.ReuseAgentID != reuse {
					t.Fatalf("second start on %s reusing %q, want %s reusing %q", host, a.ReuseAgentID, c.host, reuse)
				}
			})
		})
	}
}

// A host the owner chose is kept, though it comes and goes or does not report the model.
func TestABotsOwnHostIsKept(t *testing.T) {
	t.Parallel()
	eachBot(t, func(t *testing.T, f *engineFixture, _ *fakeModels, slug string) {
		f.exec(`UPDATE bots SET host = 'a-laptop'`)
		f.exec(`UPDATE hosts SET providers = '[]' WHERE name = 'a-laptop'`)
		m := f.post(slug, "Hi")
		f.pass()
		if host, _ := f.startedOn(m.TurnID); host != "a-laptop" {
			t.Fatalf("started on %s", host)
		}
	})
}

// A group with nothing to offer on any host leaves the bot its fixed model, on a host that has it.
func TestAGroupsFixedModelRunsOnAHostThatHasIt(t *testing.T) {
	t.Parallel()
	f, models := placed(t)
	f.cannotRun(models, "always-on-b")
	models.hosts["always-on-c"] = models.hosts["always-on-b"]
	f.exec(`UPDATE bots SET provider = 'claude', model = 'claude-haiku-5-5' WHERE slug = $1`, groupBot)
	m := f.post(groupBot, "Hi")
	f.pass()
	if host, a := f.startedOn(m.TurnID); host != "always-on-c" || a.Model != "claude-haiku-5-5" {
		t.Fatalf("started on %s: %s", host, a.Model)
	}
}

func TestABotNoHostCanRunSaysSoAndStartsOnceOneCan(t *testing.T) {
	t.Parallel()
	eachBot(t, func(t *testing.T, f *engineFixture, models *fakeModels, slug string) {
		f.cannotRun(models, "always-on-b")
		f.cannotRun(models, "always-on-c")
		m := f.post(slug, "Hi")
		f.pass()
		want := []string{"could not start: no always-on connected host can run the bot's model claude/claude-opus-5-5"}
		if slug == groupBot {
			want = []string{`could not start: no always-on connected host can run the bot's model group "Frontier Models"`,
				"on always-on-b: Quota reserve", "on always-on-c: Quota reserve"}
		}
		check := func(turn Turn) {
			t.Helper()
			for _, w := range want {
				if !strings.Contains(turn.Error, w) {
					t.Fatalf("error %q lacks %q", turn.Error, w)
				}
			}
		}
		turn, _ := f.turn(m.TurnID)
		if turn.Status != TurnQueued || turn.StartRetryAt == nil || turn.StartFailures != 1 {
			t.Fatalf("turn = %+v", turn)
		}
		check(turn)
		if n := f.count(`SELECT count(*) FROM workflow_model_suggestions`); n != 0 || f.starts() != 0 {
			t.Fatalf("%d suggestions and %d starts left behind", n, f.starts())
		}

		// Every host going away meanwhile is what it waits for then: it says that, and no more what the last try met.
		f.exec(`UPDATE hosts SET connected = false`)
		f.clock.Add(turn.StartRetryAt.Sub(f.clock.Now()))
		f.pass()
		if turn, _ = f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartFailures != 1 || !strings.HasPrefix(turn.Error, couldNotStart+ErrNoHost.Msg+": ") || strings.Contains(turn.Error, "can run the bot's model") {
			t.Fatalf("with every host gone, turn = %+v", turn)
		}

		f.exec(`UPDATE hosts SET connected = true`)
		f.exec(`UPDATE hosts SET providers = $1 WHERE name = 'always-on-c'`, []byte(testCatalog))
		models.hosts["always-on-c"] = choice("claude", "claude-opus-5-5", "high")
		f.pass()
		if host, _ := f.startedOn(m.TurnID); host != "always-on-c" {
			t.Fatalf("started on %s", host)
		}
	})
}

func TestABotWaitsWhileNoAlwaysOnHostIsConnected(t *testing.T) {
	t.Parallel()
	eachBot(t, func(t *testing.T, f *engineFixture, models *fakeModels, slug string) {
		f.exec(`UPDATE hosts SET connected = false WHERE name <> 'a-laptop'`)
		m := f.post(slug, "Hi")
		f.pass()
		turn, _ := f.turn(m.TurnID)
		if turn.Status != TurnQueued || turn.StartFailures != 0 || !strings.Contains(turn.Error, ErrNoHost.Msg) || len(models.asked) != 0 {
			t.Fatalf("turn = %+v, asked %+v", turn, models.asked)
		}
	})
}

// A gate runs no model, so any always-on host will do.
func TestAGateRunsOnAnAlwaysOnHostWhateverItsModels(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ pinned, host string }{
		"no host of its own": {"", "always-on-b"},
		"its own host":       {"a-laptop", "a-laptop"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, models := placed(t)
			f.cannotRun(models, "always-on-b")
			f.cannotRun(models, "always-on-c")
			f.exec(`UPDATE bots SET host = $1`, c.pinned)
			f.gated(fixedBot, RoutineSpec{Every: str("24h")})
			if gates := f.commands(hostclient.BotGateRunKind); len(gates) != 1 || gates[0].Host != c.host {
				t.Fatalf("gates = %+v, want one on %s", gates, c.host)
			}
		})
	}
}

// Threads that run at once are each placed on a host that can run them. On an older host, with one
// folder for all, the second waits its turn: no failure, and no suggestion spent.
func TestThreadsAtOnceStartOnAHostThatCanRunThem(t *testing.T) {
	t.Parallel()
	for name, lanes := range map[string]bool{"a folder each": true, "one folder": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachBot(t, func(t *testing.T, f *engineFixture, models *fakeModels, slug string) {
				f.cannotRun(models, "always-on-b")
				f.maxTurns(slug, 3)
				if lanes {
					f.laneHosts()
				}
				first := f.say(slug, "", "Hi")
				f.pass()
				second := f.say(slug, f.thread(slug, "Aside"), "Meanwhile")
				f.pass()
				if host, _ := f.startedOn(first); host != "always-on-c" {
					t.Fatalf("first thread on %s", host)
				}
				starts := 1
				if lanes {
					starts = 2
					if host, a := f.startedOn(second); host != "always-on-c" || a.LaneID == "" {
						t.Fatalf("second thread on %s in lane folder %q", host, a.LaneID)
					}
				} else if turn, _ := f.turn(second); turn.Status != TurnQueued || turn.StartFailures != 0 || turn.Error != "" {
					t.Fatalf("second thread = %+v", turn)
				}
				if slug == fixedBot {
					starts = 0 // it asks for no suggestion
				}
				if n := f.count(`SELECT count(*) FROM workflow_model_suggestions`); n != starts {
					t.Fatalf("%d suggestions, want %d", n, starts)
				}
			})
		})
	}
}
