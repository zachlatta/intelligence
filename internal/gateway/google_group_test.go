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
// says the group comes back.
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

func TestGroupHoldLastsAsLongAsGoogleSays(t *testing.T) {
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

// meter stores a reading of login a's window, observed age ago and resetting in left.
func (f *groupFixture) meter(t *testing.T, window string, used float64, age, left time.Duration) {
	t.Helper()
	seconds := map[string]int{"5h": 5 * 3600, "7d": 7 * 86400}[window[strings.LastIndexByte(window, '/')+1:]]
	at := f.clk.now().Add(-age)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_accounts (provider, account, label, first_seen, last_seen)
		VALUES ('antigravity', 'a@example.com', 'a', $1, $1) ON CONFLICT DO NOTHING`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ('antigravity', 'a@example.com', $1, $2, $3, $4, $5, $5)`, window, seconds, used, f.clk.now().Add(left), at); err != nil {
		t.Fatal(err)
	}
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
		{"a newer reading shows quota", func(t *testing.T, f *groupFixture) { f.meter(t, "claude-gpt/5h", 3, 0, 5*time.Hour) }},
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
			f.want(t, f.generate(t, claudeModel), 429, "") // held by the reading
			c.change(t, f)
			// Google is asked again. It still refuses: now nothing says for how long, so a minute.
			f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel)
			r := f.generate(t, claudeModel)
			f.want(t, r, 429, "")
			if r.header.Get("Retry-After") != "60" {
				t.Fatalf("retry-after %s, want 60: the void hold must give way to the new one", r.header.Get("Retry-After"))
			}
			f.refuses("a", "claude", "")
			f.clk.add(61 * time.Second)
			f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
		})
	}
}

// With two logins, only the used-up group moves to the other one, and stays there; the session's
// other calls stay where they were.
func TestAUsedUpGroupAloneFailsOver(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
	f.refuses("a", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel+", b streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, claudeModel), 200, "b streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.call(t, "fetchAvailableModels", `{}`), 200, "a fetchAvailableModels")

	// The hold's end does not move the group back: its prompt cache is on b now.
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

// A generation whose group cannot be read is held on its own, for a minute at most whatever Google
// says, and blocks nothing that can be read; nor does a held group block it.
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

func TestModelGroupOfARequest(t *testing.T) {
	t.Parallel()
	google, claude, codex := Google(nil), Anthropic(nil), OpenAI(nil)
	req := func(method string, hdr ...string) *http.Request {
		r := httptest.NewRequest(method, "/", nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		return r
	}
	body := []byte(`{"model":"` + claudeModel + `"}`)
	for _, c := range []struct {
		name       string
		prov       *Provider
		r          *http.Request
		rest       string
		replayable bool
		want       string
	}{
		{"streaming", google, req("POST"), "/v1internal:streamGenerateContent", true, "claude-gpt"},
		{"not streaming", google, req("POST"), "/v1internal:generateContent", true, "claude-gpt"},
		{"not a generation", google, req("POST"), "/v1internal:loadCodeAssist", true, ""},
		{"past the replay buffer", google, req("POST"), "/v1internal:generateContent", false, unknownGroup},
		{"encoded", google, req("POST", "Content-Encoding", "gzip"), "/v1internal:generateContent", true, unknownGroup},
		{"claude", claude, req("POST"), "/v1/messages", true, ""},
		{"codex", codex, req("POST"), "/backend-api/codex/responses", true, ""},
	} {
		if got := c.prov.modelGroup(c.r, c.rest, body, c.replayable); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestClearCoolingClearsGroupHolds(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.refuses("a", "claude", bareRefusal)
	f.refuses("b", "claude", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel+", b streamGenerateContent "+claudeModel)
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
	var held string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT string_agg(login || ' ' || model_group, ',') FROM gateway_group_holds WHERE held`).Scan(&held); err != nil || held != "b@example.com claude-gpt" {
		t.Fatalf("held: %q (%v), want b's alone", held, err)
	}
}

// A whole login's hold (one an older gateway wrote, or a refusal of a call that is no generation)
// still stops everything on it, and a longer hold is not cut short by a later, shorter one.
func TestWholeLoginHoldsAndLongerHoldsStand(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	now := f.clk.now()
	hour := groupHold{until: now.Add(time.Hour), source: holdByUpstream}
	minute := groupHold{until: now.Add(time.Minute), source: holdByDefault}
	for _, h := range []groupHold{hour, minute} {
		if err := f.router.HoldGroup(t.Context(), 1, f.logins["a"].ID, "gemini", h, "test"); err != nil {
			t.Fatal(err)
		}
	}
	r := f.generate(t, geminiModel)
	f.want(t, r, 429, "")
	if r.header.Get("Retry-After") != "3600" {
		t.Fatalf("retry-after %s, want 3600", r.header.Get("Retry-After"))
	}
	if err := f.router.Cool(t.Context(), 1, f.logins["a"].ID, now.Add(time.Minute), "test"); err != nil {
		t.Fatal(err)
	}
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 429, "")
	f.want(t, f.generate(t, claudeModel), 429, "")
}

// Until the server has run the migration that adds the holds' table, this gateway serves as if
// nothing were held: it neither fails a request nor falls back to holding the whole login.
func TestTheGatewayServesBeforeTheHoldsMigration(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	if _, err := f.d.Owner.Exec(t.Context(), `DROP TABLE gateway_login_group_holds CASCADE`); err != nil {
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

func TestNoLoginErrorNamesTheGroup(t *testing.T) {
	t.Parallel()
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		e    NoLoginError
		want []string
	}{
		{NoLoginError{RetryAt: at, Group: "claude-gpt", Source: holdByMeter}, []string{"claude-gpt", "is used up", "2030-01-02T03:04:05Z", "other"}},
		{NoLoginError{RetryAt: at, Group: "gemini", Source: holdByDefault}, []string{"gemini", "used up or rate-limited", "2030-01-02T03:04:05Z", "other"}},
		{NoLoginError{RetryAt: at, Group: unknownGroup, Source: holdByDefault}, []string{"cannot tell", "2030-01-02T03:04:05Z"}},
		{NoLoginError{RetryAt: at}, []string{"every antigravity subscription login is rate-limited until 2030-01-02T03:04:05Z"}},
	} {
		msg := c.e.refusal(antigravity)
		for _, w := range c.want {
			if !strings.Contains(msg, w) {
				t.Errorf("%s: %q lacks %q", fmt.Sprint(c.e.Group), msg, w)
			}
		}
	}
}
