package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (f *filingFixture) addRoutine(slug string) string {
	f.t.Helper()
	rec := call(f.t, f.h, http.MethodPost, "/api/bots/"+slug+"/routines", `{"name":"Hourly check","instructions":"Look.","every":"1h"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		f.t.Fatalf("create routine for %s = %d %s", slug, rec.Code, rec.Body)
	}
	var r bot.Routine
	decodeBotBody(f.t, rec.Body.Bytes(), &r)
	return r.ID
}

// Proposals for routines, model groups and plans are held to the live check as any other. The same change to another
// routine or group is another proposal, one with no payload is refused, and what a bot does to its own routine asks
// nobody and needs no check.
func TestRoutineAndModelProposalsAreCheckedBeforeAsking(t *testing.T) {
	t.Parallel()
	f := newFilingFixture(t)
	ts := f.h.(*testServer)
	modelsForTest(t, f.h)
	_, r1 := botWithRoutine(t, f.h, "scout")
	r2 := f.addRoutine("scout")
	group := func(name string) string {
		t.Helper()
		_, token := mintMCP(t, f.h)
		p := fileMCP(t, f.h, token, map[string]any{"operation": "model_group_create", "summary": "S", "modelGroup": map[string]any{"name": name,
			"members": []any{map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": "high", "login": "one", "longWindow": "7d"}}}})
		mustDecide(t, f.h, p.ID, "approve")
		return ts.oneText(t, `SELECT id FROM model_groups WHERE name = $1`, name)
	}
	g1, g2 := group("First"), group("Other")
	pause := func(id, words string) string {
		return `{"operation":"bot_routine_update","botSlug":"scout","routineId":"` + id + `","summary":"` + words + `","routine":{"status":"paused"}`
	}
	drop := func(id, words string) string {
		return `{"operation":"model_group_delete","modelGroupId":"` + id + `","summary":"` + words + `"`
	}
	add := func(name, words string) string {
		return `{"operation":"bot_routine_create","botSlug":"scout","summary":"` + words + `","routine":{"name":"` + name + `","instructions":"Look.","every":"2h"}`
	}
	remove := func(id, words string) string {
		return `{"operation":"bot_routine_delete","botSlug":"scout","routineId":"` + id + `","summary":"` + words + `"`
	}
	for _, c := range []struct{ name, same, again, other string }{
		{"a routine's change", pause(r1.ID, "S"), pause(r1.ID, "T"), pause(r2, "S")},
		{"a new routine", add("Daily", "S"), add("Daily", "T"), add("Weekly", "S")},
		{"a routine's end", remove(r1.ID, "S"), remove(r1.ID, "T"), remove(r2, "S")},
		{"a group's end", drop(g1, "S"), drop(g1, "T"), drop(g2, "S")},
	} {
		id := f.want(c.name, c.same, "filed: not proposed already")
		f.want(c.name+", again", c.again, "proposal "+id+" is the same and waits already")
		f.want(c.name+", of another", c.other, "filed: not proposed already")
		f.owner("/api/workflow-proposals/"+id+"/reject", `{}`)
		f.want(c.name+", turned down", c.again, "the owner turned the same down in proposal "+id)
	}
	plan := `{"operation":"plan_update","summary":"S","plan":{"provider":"claude","enabled":false}`
	f.want("the same plan", plan, "proposal "+f.want("a plan", plan, "filed: not proposed already")+" is the same and waits already")

	hdr := func() map[string]string {
		h := hostJSON(f.key)
		h[workflow.AgentHeader] = "agent-1"
		return h
	}
	for _, op := range []string{"plan_update", "model_group_create", "bot_routine_update"} {
		if rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals", `{"operation":"`+op+`","summary":"S"}`, hdr()); rec.Code != http.StatusBadRequest {
			t.Errorf("%s with nothing in it = %d %s", op, rec.Code, rec.Body)
		}
	}

	own := f.addRoutine("example-bot")
	change := func(routine string) string {
		return `{"operation":"bot_routine_update","botSlug":"example-bot","routineId":"` + own + `","summary":"S","routine":` + routine + `}`
	}
	var out filedForTest
	rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals", change(`{"status":"paused"}`), withTurnKey(ts, hdr(), f.turn))
	if rec.Code == http.StatusCreated {
		decodeBotBody(t, rec.Body.Bytes(), &out)
	}
	if out.PreApproval != "own_routine" {
		t.Errorf("a bot's change to its own routine = %d %s, want it applied with no check", rec.Code, rec.Body)
	}
	for name, headers := range map[string]map[string]string{"without its turn's key": hdr(), "that the owner decides": withTurnKey(ts, hdr(), f.turn)} {
		if rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals", change(`{"postsToMain":true}`), headers); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("a change to its own routine %s = %d %s, want a check first", name, rec.Code, rec.Body)
		}
	}
}

// A turn's key says which bot asks, whatever the request says of its agent: what the owner decides needs a check, and
// goes out with it.
func TestAProvenTurnIsCheckedWhateverAgentItNames(t *testing.T) {
	t.Parallel()
	for name, agent := range map[string]string{"none": "", "another": "agent-unknown"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFilingFixture(t)
			ts := f.h.(*testServer)
			own := f.addRoutine("example-bot")
			file := func(routine, check string) (int, string) {
				t.Helper()
				hdr := withTurnKey(ts, hostJSON(f.key), f.turn)
				if agent != "" {
					hdr[workflow.AgentHeader] = agent
				}
				rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals", `{"operation":"bot_routine_update","botSlug":"example-bot","routineId":"`+own+`","summary":"S","routine":`+routine+check+`}`, hdr)
				return rec.Code, rec.Body.String()
			}
			const count = `SELECT count(*) FROM workflow_proposals WHERE status = 'pending'`
			code, answer := file(`{"postsToMain":true}`, "")
			id := askCheckIDRe.FindStringSubmatch(answer)
			if code != http.StatusUnprocessableEntity || id == nil || ts.oneText(t, count) != "0" {
				t.Fatalf("without a check = %d %s, with %s waiting", code, answer, ts.oneText(t, count))
			}
			if code, answer := file(`{"postsToMain":true}`, `,"check":"`+id[1]+`"`); code != http.StatusCreated || ts.oneText(t, count) != "1" {
				t.Errorf("with the check = %d %s", code, answer)
			}
			if code, answer := file(`{"status":"paused"}`, ""); code != http.StatusCreated || !strings.Contains(answer, `"preApproval":"own_routine"`) {
				t.Errorf("what it may do itself = %d %s", code, answer)
			}
		})
	}
}
