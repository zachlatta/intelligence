package gateway

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// refusalUntil makes Google refuse a Claude generation with h, and returns when the gateway then
// says the model comes back.
func (f *groupFixture) refusalUntil(t *testing.T, h http.HandlerFunc) time.Duration {
	t.Helper()
	f.mu.Lock()
	f.refuse["a claude"] = h
	f.mu.Unlock()
	f.generate(t, claudeModel)
	f.upstream()
	r := f.generate(t, claudeModel)
	f.want(t, r, 429, "")
	d, err := time.ParseDuration(r.header.Get("Retry-After") + "s")
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestModelHoldLastsAsLongAsGoogleSays(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	body := `{"error":{"code":429,"message":"You have exhausted your capacity on this model.","status":"RESOURCE_EXHAUSTED","details":[
		{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","domain":"cloudcode-pa.googleapis.com","metadata":{"quotaResetDelay":"2h19m55s"}}]}}`
	got := f.refusalUntil(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip") // agy asks for it
		w.WriteHeader(429)
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, body)
		_ = zw.Close()
	})
	if want := 2*time.Hour + 19*time.Minute + 55*time.Second; got != want {
		t.Fatalf("held %v, want %v", got, want)
	}
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
}

func TestPlanLimitMovesOnlyTheAffectedGroup(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES ($1,'antigravity','a@example.com','USD',25)`, f.acct); err != nil {
		t.Fatal(err)
	}
	f.meter(t, "claude-gpt/5h", 25, time.Hour, 2*time.Hour)
	f.want(t, f.generate(t, claudeModel), 200, "b streamGenerateContent "+claudeModel)
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
}

func TestGoogleRetryAt(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	detail := func(s string) string { return `{"error":{"code":429,"message":"m","details":[` + s + `]}}` }
	retry := func(d string) string {
		return `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"` + d + `"}`
	}
	info := func(meta string) string {
		return `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{` + meta + `}}`
	}
	for _, c := range []struct {
		name, body string
		want       time.Duration // zero: none known
	}{
		{"retry info", detail(retry("90s")), 90 * time.Second},
		{"fraction", detail(retry("51820.5s")), 51820*time.Second + 500*time.Millisecond},
		{"reset delay", detail(info(`"quotaResetDelay":"1h2m3s"`)), time.Hour + 2*time.Minute + 3*time.Second},
		{"reset time", detail(info(`"quotaResetTimeStamp":"2030-01-02T05:04:05Z"`)), 2 * time.Hour},
		{"every limit must pass", detail(retry("3s") + "," + info(`"quotaResetDelay":"1h"`)), time.Hour},
		{"in an array", "[" + detail(retry("90s")) + "]", 90 * time.Second},
		{"message", `{"error":{"message":"Your quota will reset after 2h19m55s."}}`, 2*time.Hour + 19*time.Minute + 55*time.Second},
		{"message, seconds", `{"error":{"message":"Please retry in 44.5s."}}`, 44*time.Second + 500*time.Millisecond},
		{"details before the message", `{"error":{"message":"reset after 5h","details":[` + retry("9s") + `]}}`, 9 * time.Second},
		{"a bad detail beside a good one", detail(`7,{"@type":3},` + retry("9s")), 9 * time.Second},
		{"zero", detail(retry("0s")), 0},
		{"negative", detail(retry("-5s")), 0},
		{"not a duration", detail(retry("soon")), 0},
		{"past", detail(info(`"quotaResetTimeStamp":"2030-01-02T01:04:05Z"`)), 0},
		{"none", bareRefusal, 0},
		{"empty", "", 0},
		{"empty array", "[]", 0},
		{"not JSON", "<html>", 0},
	} {
		at, ok := googleRetryAt([]byte(c.body), now)
		if ok != (c.want > 0) || ok && at.Sub(now) != c.want {
			t.Errorf("%s: %v %v, want %v", c.name, at.Sub(now), ok, c.want)
		}
	}
}

func TestPlanLimitUnclassified(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES ($1,'antigravity','a@example.com','USD',30)`, f.acct); err != nil {
		t.Fatal(err)
	}
	f.meter(t, "claude-gpt/5h", 30, time.Minute, time.Hour)
	for _, body := range []string{
		`{"project":"p","model":"` + claudeModel + `","request":{"contents":[]},"metadata\u0031":{}}`,
		`{"project":"p","model":"` + claudeModel + `","request":{"data":"` + strings.Repeat("x", maxReplayBody) + `"}}`,
	} {
		r := f.call(t, "streamGenerateContent", body)
		if hit := f.upstream(); hit != "" || r.status != 429 {
			t.Errorf("unknown generation at limit: %d reached %s", r.status, hit)
		}
	}
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
}

func TestPlanLimitQuotaResponse(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES ($1,'antigravity','a@example.com','USD',30)`, f.acct); err != nil {
		t.Fatal(err)
	}
	f.meter(t, "claude-gpt/5h", 30, time.Minute, time.Hour)
	r := f.generate(t, claudeModel)
	f.want(t, r, 429, "")
	if r.header.Get("Retry-After") != "3600" || !strings.Contains(r.body, "the claude-gpt model group of antigravity is used up") {
		t.Errorf("wrong retry: %v %s", r.header, r.body)
	}
	f.meter(t, "claude-gpt/5h", 29, 0, time.Hour)
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
}

// With no retry time in Google's answer, a fresh reading that the group is used up holds it until
// its reset; anything less certain holds it a minute only.
func TestGroupHoldByTheMeter(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		meter func(t *testing.T, f *groupFixture)
		want  time.Duration
	}{
		{"no reading", func(*testing.T, *groupFixture) {}, defaultCooling429},
		{"fresh and used up", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 100, 2*time.Minute, 3*time.Hour) }, 3 * time.Hour},
		{"both windows used up: the later reset", func(t *testing.T, f *groupFixture) {
			f.meter(t, "claude-gpt/5h", 100, time.Minute, 3*time.Hour)
			f.meter(t, "claude-gpt/7d", 100, time.Minute, 50*time.Hour)
		}, 50 * time.Hour},
		{"not quite used up", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 99.5, time.Minute, 3*time.Hour) }, defaultCooling429},
		{"old", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 100, 20*time.Minute, 3*time.Hour) }, defaultCooling429},
		{"a newer reading says otherwise", func(t *testing.T, f *groupFixture) {
			f.meter(t, "claude-gpt/5h", 100, 4*time.Minute, 3*time.Hour)
			f.meter(t, "claude-gpt/5h", 2, time.Minute, 5*time.Hour)
		}, defaultCooling429},
		{"reset passed", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 100, time.Minute, -time.Second) }, defaultCooling429},
		{"a reset past the window's length", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 100, time.Minute, 30*time.Hour) }, defaultCooling429},
		{"the other group's", func(t *testing.T, f *groupFixture) { f.meter(t, "gemini/5h", 100, time.Minute, 3*time.Hour) }, defaultCooling429},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, "a")
			c.meter(t, f)
			got := f.refusalUntil(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(429)
				_, _ = io.WriteString(w, bareRefusal)
			})
			if got != c.want {
				t.Fatalf("held %v, want %v", got, c.want)
			}
		})
	}
}

// A hold by the meter stands only while a fresh reading still says the group is used up: a wrong
// reading, or a meter gone quiet, costs one more try of Google, never the hours to the reset.
func TestAMeterHoldEndsWhenTheMeterNoLongerConfirmsIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		change func(t *testing.T, f *groupFixture)
	}{
		{"a newer reading shows quota", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 3, 61*time.Second, 5*time.Hour) }},
		{"the meter went quiet", func(t *testing.T, f *groupFixture) {
			if _, err := f.d.Owner.Exec(t.Context(), `UPDATE usage_readings SET first_observed = now() - interval '16 minutes', last_observed = now() - interval '16 minutes'`); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, "a")
			f.meter(t, "claude-gpt/5h", 100, time.Minute, 4*time.Hour)
			f.refuses("a", "claude", bareRefusal)
			f.generate(t, claudeModel)
			f.upstream()
			f.clk.add(61 * time.Second)                    // the model's own hold is over
			f.want(t, f.generate(t, claudeModel), 429, "") // held by the reading
			c.change(t, f)
			// Google is asked again. It still refuses: now nothing says for how long, so a minute.
			f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel)
			r := f.generate(t, claudeModel)
			f.want(t, r, 429, "")
			if r.header.Get("Retry-After") != "60" {
				t.Fatalf("retry-after %s, want 60: the group's hold no longer counts", r.header.Get("Retry-After"))
			}
			f.refuses("a", "claude", "")
			f.clk.add(61 * time.Second)
			f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
		})
	}
}

// With two logins, only the refused model moves to the other one, and stays there; the session's
// other calls stay where they were.
func TestARefusedModelStaysWhereItMoved(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
	f.refuses("a", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel+", b streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, claudeModel), 200, "b streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.call(t, "fetchAvailableModels", `{}`), 200, "a fetchAvailableModels")

	// The hold's end does not move the model back: its prompt cache is on b now.
	f.refuses("a", "claude", "")
	f.clk.add(2 * time.Minute)
	f.want(t, f.generate(t, claudeModel), 200, "b streamGenerateContent "+claudeModel)

	// Used up on b too, it goes back to a; on both, it is refused until the first comes back.
	f.refuses("b", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 200, "b streamGenerateContent "+claudeModel+", a streamGenerateContent "+claudeModel)
	f.clk.add(20 * time.Second)
	f.refuses("a", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel)
	r := f.generate(t, claudeModel)
	f.want(t, r, 429, "")
	if r.header.Get("Retry-After") != "40" {
		t.Fatalf("retry-after %s, want b's 40", r.header.Get("Retry-After"))
	}
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
}

// A used-up group moves to the other login model by model, as each is asked for, without asking the
// first login again; the other group stays.
func TestAUsedUpGroupAloneFailsOver(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.meter(t, "claude-gpt/5h", 100, time.Minute, 2*time.Hour)
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
	f.refuses("a", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel+", b streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, gptModel), 200, "b streamGenerateContent "+gptModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.call(t, "fetchAvailableModels", `{}`), 200, "a fetchAvailableModels")
}

// A generation whose model cannot be placed is held on its own, for a minute at most whatever Google
// says, and blocks nothing that can be read; nor does a held model block it.
func TestAnUnreadableModelHoldsOnlyItsOwnKind(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.refuses("a", "mystery", `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"7200s"}]}}`)
	f.want(t, f.generate(t, "mystery-1"), 429, "a streamGenerateContent mystery-1")
	r := f.generate(t, "mystery-1")
	f.want(t, r, 429, "")
	if r.header.Get("Retry-After") != "60" {
		t.Fatalf("retry-after %s, want 60", r.header.Get("Retry-After"))
	}
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")

	f.clk.add(61 * time.Second)
	f.refuses("a", "claude", bareRefusal)
	f.generate(t, claudeModel)
	f.upstream()
	f.refuses("a", "mystery", "")
	f.want(t, f.generate(t, "mystery-1"), 200, "a streamGenerateContent mystery-1")
}

func TestGenerationModel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, body, want string }{
		{"agy's order", `{"project":"p","requestId":"r","request":{"model":"inner","contents":[{"text":"a \"model\": \"x\""}]},"model":"gemini-x","requestType":"agent"}`, "gemini-x"},
		{"none", `{"request":{"model":"claude-x"}}`, ""},
		{"twice", `{"model":"claude-x","model":"gemini-x"}`, ""},
		{"another spelling", `{"model":"claude-x","Model":"gemini-x"}`, ""},
		{"an escaped key", `{"model":"claude-x","mode\u006c":"gemini-x"}`, ""},
		{"an escaped value", `{"model":"claude\u002dx"}`, ""},
		{"not a string", `{"model":7}`, ""},
		{"too long", `{"model":"` + strings.Repeat("x", 201) + `"}`, ""},
		{"the longest", `{"model":"` + strings.Repeat("x", 200) + `"}`, strings.Repeat("x", 200)},
		{"empty name", `{"model":""}`, ""},
		{"a space in the name", `{"model":"claude x"}`, ""},
		{"not ASCII", `{"model":"claude-é"}`, ""},
		{"markup", `{"model":"claude<b>"}`, ""},
		{"cut short", `{"model":"claude-x","request":{`, ""},
		{"trailing", `{"model":"claude-x"}{}`, ""},
		{"empty object", `{}`, ""},
		{"empty", ``, ""},
		{"an array", `["model"]`, ""},
	} {
		if got := generationModel([]byte(c.body)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A long prompt is walked in place, not copied.
// Not parallel: it counts allocations.
func TestGenerationModelCopiesNoPrompt(t *testing.T) {
	big := []byte(`{"request":{"text":"` + strings.Repeat("word ", 400_000) + `"},"model":"claude-x"}`)
	if n := testing.AllocsPerRun(5, func() { _ = generationModel(big) }); n > 2 {
		t.Errorf("%v allocations for a %d-byte body", n, len(big))
	}
}

func TestGenerationOfARequest(t *testing.T) {
	t.Parallel()
	google, claude, codex := Google(nil), Anthropic(nil), OpenAI(nil)
	req := func(method string, hdr ...string) *http.Request {
		r := httptest.NewRequest(method, "/", nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		return r
	}
	body := `{"model":"` + claudeModel + `"}`
	const generate = "/v1internal:generateContent"
	for _, c := range []struct {
		name         string
		prov         *Provider
		r            *http.Request
		rest, body   string
		replayable   bool
		model, group string
		unread       string // a word of why the model could not be read
	}{
		{"streaming", google, req("POST"), "/v1internal:streamGenerateContent", body, true, claudeModel, "claude-gpt", ""},
		{"not streaming", google, req("POST"), generate, body, true, claudeModel, "claude-gpt", ""},
		{"not a generation", google, req("POST"), "/v1internal:loadCodeAssist", body, true, "", "", ""},
		{"of neither group", google, req("POST"), generate, `{"model":"mystery-1"}`, true, unknownModel, "", ""},
		{"past the replay buffer", google, req("POST"), generate, body, false, unknownModel, "", "large"},
		{"encoded", google, req("POST", "Content-Encoding", "gzip"), generate, body, true, unknownModel, "", "compressed"},
		{"no model", google, req("POST"), generate, `{}`, true, unknownModel, "", "JSON"},
		{"claude", claude, req("POST"), "/v1/messages", body, true, "", "", ""},
		{"codex", codex, req("POST"), "/backend-api/codex/responses", body, true, "", "", ""},
	} {
		model, group, unread := c.prov.generationOf(c.r, c.rest, []byte(c.body), c.replayable)
		if model != c.model || group != c.group || (unread == "") != (c.unread == "") || !strings.Contains(unread, c.unread) {
			t.Errorf("%s: %q %q %q, want %q %q %q", c.name, model, group, unread, c.model, c.group, c.unread)
		}
	}
}

// Should generations stop being readable, the log says so, once an hour at most, with nothing of
// the request in it.
func TestAnUnreadableModelIsLoggedOnceAnHour(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	logs := &lockedBuffer{}
	f.router.Logf = logs.logf
	lines := func(want int, when string) {
		t.Helper()
		if got := strings.Count(logs.String(), "model cannot be read"); got != want {
			t.Fatalf("%s: %d lines, want %d:\n%s", when, got, want, logs.String())
		}
	}
	f.generate(t, geminiModel)
	f.generate(t, "mystery-1") // read, though of neither group
	lines(0, "readable")
	for range 3 {
		if r := f.call(t, "generateContent", `{"model":"private words"}`); r.status != 200 {
			t.Fatalf("an unreadable model: %d %s", r.status, r.body)
		}
	}
	lines(1, "three unreadable")
	f.clk.add(59 * time.Minute)
	f.call(t, "generateContent", `{}`)
	lines(1, "within the hour")
	f.clk.add(time.Minute)
	f.call(t, "generateContent", `{}`)
	lines(2, "an hour on")
	if strings.Contains(logs.String(), "private") {
		t.Fatalf("the request is in the log:\n%s", logs.String())
	}
}

// heldOn is the login's holds in force, as "scope name" in order.
func (f *groupFixture) heldOn(t *testing.T, name string) string {
	t.Helper()
	var held string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT coalesce(string_agg(scope || ' ' || name, ', ' ORDER BY scope, name), '')
		FROM gateway_holds WHERE held AND login_id = $1::uuid`, f.logins[name].ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	return held
}

func TestClearCoolingClearsModelAndGroupHolds(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.meter(t, "claude-gpt/5h", 100, time.Minute, 2*time.Hour)
	f.refuses("a", "claude", bareRefusal)
	f.refuses("b", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel+", b streamGenerateContent "+claudeModel)
	if got, want := f.heldOn(t, "a"), "group claude-gpt, model "+claudeModel; got != want {
		t.Fatalf("held on a: %q, want %q", got, want)
	}
	f.refuses("a", "claude", "")
	for i, want := range []bool{true, false} {
		if cleared, err := f.router.ClearCooling(t.Context(), 1, f.logins["a"].ID); err != nil || cleared != want {
			t.Fatalf("clear %d: %v %v, want %v", i, cleared, err, want)
		}
	}
	if _, err := f.router.ClearCooling(t.Context(), 2, f.logins["b"].ID); err == nil {
		t.Fatal("another account cleared the login")
	}
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
	if a, b := f.heldOn(t, "a"), f.heldOn(t, "b"); a != "" || b != "model "+claudeModel {
		t.Fatalf("held on a %q and b %q, want b's model alone", a, b)
	}
}

func modelHold(name string, until time.Time) hold {
	return hold{scope: holdModel, name: name, until: until, source: holdByUpstream}
}

// A whole login's hold (one an older gateway wrote, or a refusal of a call that is no generation)
// still stops everything on it, and a longer hold is not cut short by a later, shorter one.
func TestWholeLoginHoldsAndLongerHoldsStand(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	now := f.clk.now()
	for _, d := range []time.Duration{time.Hour, time.Minute} {
		if err := f.router.Hold(t.Context(), 1, f.logins["a"].ID, []hold{modelHold(geminiModel, now.Add(d))}, "test"); err != nil {
			t.Fatal(err)
		}
	}
	f.wantRefusal(t, f.generate(t, geminiModel), time.Hour, "the model "+geminiModel, "model group")
	if err := f.router.Cool(t.Context(), 1, f.logins["a"].ID, now.Add(time.Minute), "test"); err != nil {
		t.Fatal(err)
	}
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 429, "")
	f.wantRefusal(t, f.generate(t, claudeModel), time.Minute, "every antigravity subscription login", "used up")
}

// Model names come from clients: a login holds at most maxModelHolds of them, dropping the ones
// that end soonest, never a group's; and ended holds are deleted.
func TestModelHoldsAreBoundedAndPruned(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	now := f.clk.now()
	put := func(login string, holds ...hold) {
		t.Helper()
		if err := f.router.Hold(t.Context(), 1, f.logins[login].ID, holds, "test"); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(login string) (n int, first string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(t.Context(), `SELECT count(*), coalesce(min(name) FILTER (WHERE scope = 'model'), '')
			FROM gateway_login_holds WHERE login_id = $1::uuid`, f.logins[login].ID).Scan(&n, &first); err != nil {
			t.Fatal(err)
		}
		return n, first
	}
	put("b", modelHold("gemini-b", now.Add(time.Minute)))
	put("a", hold{scope: holdGroup, name: "gemini", until: now.Add(time.Second), source: holdByMeter, window: "gemini/5h"})
	for i := range maxModelHolds + 5 {
		put("a", modelHold(fmt.Sprintf("gemini-%03d", i), now.Add(time.Hour+time.Duration(i)*time.Minute)))
	}
	if n, first := rows("a"); n != maxModelHolds+1 || first != "gemini-005" {
		t.Fatalf("%d holds from %s, want the group's and the %d models that end last", n, first, maxModelHolds)
	}
	// A new hold is kept though it ends before every other.
	put("a", modelHold("gemini-new", now.Add(time.Minute)))
	if n, first := rows("a"); n != maxModelHolds+1 || first != "gemini-006" || !strings.Contains(f.heldOn(t, "a"), "gemini-new") {
		t.Fatalf("%d holds from %s: %s", n, first, f.heldOn(t, "a"))
	}
	// Writing one on a login deletes its ended ones, and pruning everyone's.
	f.clk.add(24 * time.Hour)
	put("a", modelHold("gemini-later", f.clk.now().Add(time.Minute)))
	if n, first := rows("a"); n != 1 || first != "gemini-later" {
		t.Fatalf("%d holds from %s after a day, want the new one", n, first)
	}
	if err := f.router.PruneHolds(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, _ := rows("a")
	if b, _ := rows("b"); a != 1 || b != 0 {
		t.Fatalf("after pruning a has %d and b %d, want 1 and 0", a, b)
	}
}

// Until the server has run the migration that adds the holds' table, this gateway serves as if
// nothing were held: it neither fails a request nor falls back to holding the whole login.
func TestTheGatewayServesBeforeTheHoldsMigration(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	if _, err := f.d.Owner.Exec(t.Context(), `DROP TABLE gateway_login_holds CASCADE`); err != nil {
		t.Fatal(err)
	}
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
	f.refuses("a", "claude", bareRefusal)
	if r := f.generate(t, claudeModel); r.status < 400 {
		t.Fatalf("refused generation: %d", r.status)
	}
	f.upstream()
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
	if _, err := f.router.ClearCooling(t.Context(), 1, f.logins["a"].ID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := f.router.PruneHolds(t.Context()); err != nil {
		t.Fatalf("prune: %v", err)
	}
}

// A refusal that passes through (the request was too large to keep, so there is no second try)
// reaches the client whole though the gateway read it for its retry time.
func TestAPassedThroughRefusalKeepsItsBody(t *testing.T) {
	t.Parallel()
	body := `{"error":{"code":429,"message":"` + strings.Repeat("x", 3*maxRefusalBody) + `"}}`
	resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	if got := peekRefusal(resp); len(got) != maxRefusalBody {
		t.Fatalf("read %d bytes, want %d", len(got), maxRefusalBody)
	}
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != body {
		t.Fatalf("the client would get %d bytes (%v), want %d", len(b), err, len(body))
	}
}

// A refusal whose body never ends does not hold up the failover for long.
func TestAStalledRefusalStillFailsOver(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.mu.Lock()
	f.refuse["a claude"] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	f.mu.Unlock()
	start := time.Now()
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel+", b streamGenerateContent "+claudeModel)
	if took := time.Since(start); took > 4*refusalBodyWait {
		t.Fatalf("the failover took %v", took)
	}
}

// The refusal names what keeps the request off every login: the group only when it is the group on
// each, else the model; and it promises nothing of other models.
func TestTheRefusalNamesWhatIsHeld(t *testing.T) {
	t.Parallel()
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	const when = "2030-01-02T03:04:05Z"
	model := modelHold(geminiModel, at)
	pause := hold{scope: holdModel, name: geminiModel, until: at, source: holdByDefault}
	group := hold{scope: holdGroup, name: "gemini", until: at, source: holdByMeter}
	later := func(h hold) hold { h.until = at.Add(time.Hour); return h }
	whole := hold{until: at}
	gemini := RouteKey{Model: geminiModel, Group: "gemini"}
	for _, c := range []struct {
		name   string
		key    RouteKey
		logins []hold
		want   string
	}{
		{"model", gemini, []hold{model}, "the model gemini-4-neon-medium of antigravity is used up or rate-limited on every login that could serve it, until " + when},
		{"model, for a default pause", gemini, []hold{pause}, "the model gemini-4-neon-medium of antigravity is used up or rate-limited on every login that could serve it. Its reset time is not known: the gateway tries again at " + when},
		{"group", gemini, []hold{group, later(group)}, "the gemini model group of antigravity is used up on every login that could serve it, until " + when},
		{"group on one, model on the other", gemini, []hold{later(group), model}, "no antigravity login can serve the model gemini-4-neon-medium until " + when},
		{"group on one, the other cooling", gemini, []hold{group, later(whole)}, "no antigravity login can serve the model gemini-4-neon-medium until " + when},
		{"cooling", gemini, []hold{whole}, "every antigravity subscription login is rate-limited until " + when},
		{"no generation", RouteKey{}, []hold{whole}, "every antigravity subscription login is rate-limited until " + when},
		{"unknown", RouteKey{Model: unknownModel}, []hold{pause}, "antigravity rate-limited a model the gateway cannot tell from the request; it refuses such requests until " + when},
	} {
		e := &NoLoginError{}
		for _, l := range c.logins {
			e.add(c.key, l)
		}
		if got := e.refusal(antigravity); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}
