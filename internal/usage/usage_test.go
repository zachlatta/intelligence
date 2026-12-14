package usage

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

var now = time.Date(2026, 11, 8, 19, 30, 0, 0, time.UTC)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

// The shape of `cswap list --json`, with made-up logins: two in one organization, one of them
// active, and a third whose usage read failed.
const cswapJSON = `{"schemaVersion":1,"activeAccountNumber":2,"accounts":[
 {"number":2,"email":"Ada@Example.com","active":true,"isOrganization":true,"organizationName":"Org","organizationUuid":"org-1",
  "usageStatus":"ok","usageAgeSeconds":12.5,"usageFetchedAt":"2026-11-08T19:29:00Z",
  "usage":{"sevenDay":{"pct":17.0,"resetsAt":"2026-11-13T11:00:00.701749+00:00","expectedPct":33.6},
           "fiveHour":{"pct":42.5,"resetsAt":"2026-11-08T21:00:00.12+00:00"},
           "scoped":[{"name":"Fable","pct":3.0,"resetsAt":"2026-11-13T11:00:00+00:00"}]}},
 {"number":1,"email":"grace@example.com","active":false,"organizationUuid":"org-1",
  "usageStatus":"ok","usageFetchedAt":"2026-11-08T19:20:00Z",
  "usage":{"sevenDay":{"pct":0.0,"resetsAt":"2026-11-14T11:59:59.560424+00:00"},"fiveHour":null,"scoped":[]}},
 {"number":3,"email":"linus@example.com","active":false,"usageStatus":"expired","usageFetchedAt":null,"usage":null}
]}`

func TestParseClaudeListsEveryLogin(t *testing.T) {
	t.Parallel()
	s := parseClaude([]byte(cswapJSON), now)
	if s.Provider != Claude || s.Error != "" {
		t.Fatalf("source = %+v", s)
	}
	want := []Account{
		{ID: "grace@example.com", Label: "grace@example.com", Slot: 1, AuthSource: AuthCswap, ObservedAt: at("2026-11-08T19:20:00Z"), Windows: []Window{
			{ID: "7d", Seconds: Week, UsedPct: 0, ResetsAt: at("2026-11-14T12:00:00Z")},
		}},
		{ID: "ada@example.com", Label: "ada@example.com", Slot: 2, Active: true, AuthSource: AuthCswap, ObservedAt: at("2026-11-08T19:29:00Z"), Windows: []Window{
			{ID: "7d", Seconds: Week, UsedPct: 17, ResetsAt: at("2026-11-13T11:00:00Z")},
			{ID: "5h", Seconds: FiveHours, UsedPct: 42.5, ResetsAt: at("2026-11-08T21:00:00Z")},
			{ID: "fable/7d", Seconds: Week, UsedPct: 3, ResetsAt: at("2026-11-13T11:00:00Z")},
		}},
		{ID: "linus@example.com", Label: "linus@example.com", Slot: 3, AuthSource: AuthCswap, ObservedAt: now, Error: "cswap usage status: expired"},
	}
	if !reflect.DeepEqual(s.Accounts, want) {
		t.Errorf("accounts =\n%+v\nwant\n%+v", s.Accounts, want)
	}
}

func TestParseClaudeKeepsTwoOrganizationsOfOneEmailApart(t *testing.T) {
	t.Parallel()
	s := parseClaude([]byte(`{"accounts":[
		{"number":1,"email":"ada@example.com","organizationUuid":"org-1","usageStatus":"ok","usage":{"sevenDay":{"pct":1,"resetsAt":"2026-11-13T11:00:00Z"}}},
		{"number":2,"email":"ada@example.com","organizationUuid":"org-2","usageStatus":"ok","usage":{"sevenDay":{"pct":2,"resetsAt":"2026-11-13T11:00:00Z"}}}]}`), now)
	if len(s.Accounts) != 2 || s.Accounts[0].ID == s.Accounts[1].ID || !strings.HasPrefix(s.Accounts[1].ID, "ada@example.com#") ||
		strings.Contains(s.Accounts[1].ID, "org-2") {
		t.Errorf("accounts = %+v", s.Accounts)
	}
}

// cswap says when each login's sign-in ends (its refresh token's hard limit), and when one is gone.
func TestParseClaudeKeepsWhenEachSignInEnds(t *testing.T) {
	t.Parallel()
	s := parseClaude([]byte(`{"accounts":[
		{"number":1,"email":"ada@example.com","usageStatus":"ok","loginExpiresAt":"2026-12-18T18:16:24Z","usage":{"sevenDay":{"pct":1,"resetsAt":"2026-11-13T11:00:00Z"}}},
		{"number":2,"email":"grace@example.com","usageStatus":"relogin_required","usage":null}]}`), now)
	if len(s.Accounts) != 2 || !s.Accounts[0].LoginExpiresAt.Equal(time.Date(2026, 12, 18, 18, 16, 24, 0, time.UTC)) ||
		!s.Accounts[1].LoginExpiresAt.IsZero() || s.Accounts[1].Error != "cswap usage status: relogin_required" {
		t.Errorf("accounts = %+v", s.Accounts)
	}
}

func TestParseClaudeRejectsGarbage(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`not json`, `{"accounts":[]}`} {
		if s := parseClaude([]byte(raw), now); s.Error == "" || len(s.Accounts) != 0 {
			t.Errorf("%s: %+v", raw, s)
		}
	}
}

const codexJSON = `{"user_id":"u","account_id":"acct-1","email":"Ada@example.com","plan_type":"pro",
 "rate_limit":{"allowed":true,"primary_window":{"used_percent":24,"limit_window_seconds":604800,"reset_at":1794379726},
               "secondary_window":{"used_percent":7.5,"limit_window_seconds":18000,"reset_at":1794175246}}}`

func TestParseCodexMeter(t *testing.T) {
	t.Parallel()
	a, err := parseCodexMeter([]byte(codexJSON), now)
	if err != nil {
		t.Fatal(err)
	}
	want := Account{ID: "ada@example.com", Label: "ada@example.com", Plan: "pro", Active: true, AuthSource: AuthCodex, ObservedAt: now, Windows: []Window{
		{ID: "7d", Seconds: Week, UsedPct: 24, ResetsAt: time.Unix(1794379726, 0).UTC().Round(time.Minute)},
		{ID: "5h", Seconds: FiveHours, UsedPct: 7.5, ResetsAt: time.Unix(1794175246, 0).UTC().Round(time.Minute)},
	}}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("account =\n%+v\nwant\n%+v", a, want)
	}
	if _, err := parseCodexMeter([]byte(`{"email":"a@example.com","rate_limit":{}}`), now); err == nil {
		t.Error("a meter with no windows parsed")
	}
}

// fakeJWT is an unsigned token with claims, the shape of Codex's id_token.
func fakeJWT(claims string) string {
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return enc(`{"alg":"none"}`) + "." + enc(claims) + ".sig"
}

func writeCodexHome(t *testing.T) string {
	home := t.TempDir()
	dir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(filepath.Join(dir, "sessions/2026/11/08"), 0o700); err != nil {
		t.Fatal(err)
	}
	idToken := fakeJWT(`{"email":"ada@example.com","https://api.openai.com/auth":{"chatgpt_plan_type":"pro"}}`)
	auth := `{"tokens":{"access_token":"tok","account_id":"acct-1","id_token":"` + idToken + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	session := `{"timestamp":"2026-11-08T17:00:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":20,"window_minutes":10080,"resets_at":1794379726},"secondary":null}}}
{"timestamp":"2026-11-08T17:00:37.749Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":23.0,"window_minutes":10080,"resets_at":1794379726},"secondary":null,"plan_type":"pro"}}}
{"timestamp":"2026-11-08T17:01:00Z","type":"response_item","payload":{"type":"message"}}
`
	if err := os.WriteFile(filepath.Join(dir, "sessions/2026/11/08/rollout-1.jsonl"), []byte(session), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestReadCodexUsesTheLiveMeterWithTheLoginsToken(t *testing.T) {
	t.Parallel()
	home := writeCodexHome(t)
	var gotAuth, gotAcct string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotAcct = r.Header.Get("Authorization"), r.Header.Get("ChatGPT-Account-Id")
		_, _ = w.Write([]byte(codexJSON))
	}))
	defer srv.Close()
	r := &Reader{Home: home, CodexURL: srv.URL, Now: func() time.Time { return now }}
	s := r.readCodex(context.Background())
	if gotAuth != "Bearer tok" || gotAcct != "acct-1" {
		t.Errorf("headers: %q %q", gotAuth, gotAcct)
	}
	if s.Error != "" || len(s.Accounts) != 1 || s.Accounts[0].Windows[0].UsedPct != 24 || s.Accounts[0].Note != "" {
		t.Errorf("source = %+v", s)
	}
}

func TestReadCodexFallsBackToTheNewestSessionReading(t *testing.T) {
	t.Parallel()
	home := writeCodexHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer srv.Close()
	r := &Reader{Home: home, CodexURL: srv.URL, Now: func() time.Time { return now }}
	s := r.readCodex(context.Background())
	if s.Error != "" || len(s.Accounts) != 1 {
		t.Fatalf("source = %+v", s)
	}
	a := s.Accounts[0]
	want := Account{ID: "ada@example.com", Label: "ada@example.com", Plan: "pro", Active: true, AuthSource: AuthCodex, ObservedAt: at("2026-11-08T17:00:37.749Z"),
		Note: "live meter unavailable (401 Unauthorized); last local session reading", Windows: []Window{
			{ID: "7d", Seconds: Week, UsedPct: 23, ResetsAt: time.Unix(1794379726, 0).UTC().Round(time.Minute)},
		}}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("account =\n%+v\nwant\n%+v", a, want)
	}
}

func TestReadCodexWithoutALoginIsMissing(t *testing.T) {
	t.Parallel()
	r := &Reader{Home: t.TempDir(), Now: func() time.Time { return now }}
	if s := r.readCodex(context.Background()); !s.Missing {
		t.Errorf("source = %+v", s)
	}
}

func TestParseMuse(t *testing.T) {
	t.Parallel()
	s := parseMuse([]byte(`{"allowance":{"asOfMs":1794166595360,"source":"mint","tier":"Muse Code Power Usage",
		"weekly":{"resetsAtMs":1794182400000,"usedPercent":25},"window":{"resetsAtMs":1794175246000,"usedPercent":0}},
		"hint":null,"reason":null,"schemaVersion":1}`), now)
	want := Source{Provider: Muse, Accounts: []Account{{ID: "default", Label: "Muse", Plan: "Muse Code Power Usage", Active: true, AuthSource: AuthMuse,
		ObservedAt: time.UnixMilli(1794166595360).UTC(), Windows: []Window{
			{ID: "7d", Seconds: Week, UsedPct: 25, ResetsAt: time.UnixMilli(1794182400000).UTC().Round(time.Minute)},
			{ID: "5h", Seconds: FiveHours, UsedPct: 0, ResetsAt: time.UnixMilli(1794175246000).UTC().Round(time.Minute)},
		}}}}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("source =\n%+v\nwant\n%+v", s, want)
	}
}

func TestParseMuseBeforeFirstUseInAWindowIsNoUsageNotAGuess(t *testing.T) {
	t.Parallel()
	s := parseMuse([]byte(`{"allowance":null,"reason":"server_sent_no_usage","schemaVersion":1}`), now)
	if s.Error != "" || len(s.Accounts) != 1 {
		t.Fatalf("source = %+v", s)
	}
	a := s.Accounts[0]
	if len(a.Windows) != 0 || a.Note == "" || a.Error != "" {
		t.Errorf("account = %+v", a)
	}
	if s := parseMuse([]byte(`{"allowance":null,"reason":"not_logged_in"}`), now); s.Error == "" {
		t.Errorf("logged out: %+v", s)
	}
}

func TestParseAntigravityKeepsEachPool(t *testing.T) {
	t.Parallel()
	s := parseAntigravity([]byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.75,"reset_time":"2026-11-14T00:00:53Z"},
			{"id":"gemini-5h","window":"5h","remaining_fraction":0.98,"reset_time":"2026-11-08T21:09:58Z"}]},
		{"name":"Claude and GPT models","buckets":[
			{"id":"x-weekly","window":"weekly","remaining_fraction":1,"reset_time":"2026-11-15T19:36:37Z"},
			{"id":"x-5h","window":"5h","remaining_fraction":null,"reset_time":"2026-11-09T00:36:37Z"}]}]}}}`), now)
	if s.Error != "" || len(s.Accounts) != 1 {
		t.Fatalf("source = %+v", s)
	}
	got := s.Accounts[0]
	want := Account{ID: "default", Label: "Antigravity", Active: true, AuthSource: AuthAntigravity, ObservedAt: now, Windows: []Window{
		{ID: "gemini/7d", Seconds: Week, UsedPct: 25, ResetsAt: at("2026-11-14T00:01:00Z")},
		{ID: "gemini/5h", Seconds: FiveHours, UsedPct: 2, ResetsAt: at("2026-11-08T21:10:00Z")},
		{ID: "claude-gpt/7d", Seconds: Week, UsedPct: 0, ResetsAt: at("2026-11-15T19:37:00Z")},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("account =\n%+v\nwant\n%+v", got, want)
	}
	if s := parseAntigravity([]byte(`{"status":"ERROR"}`), now); s.Error == "" {
		t.Errorf("failed status: %+v", s)
	}
}

func TestResetTimeTreatsEpochOrEarlierAsUnset(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"", "not-a-time", "1970-01-01T00:00:00Z", "1970-01-01T00:00:00.5Z", "1969-12-31T23:59:59Z"} {
		if got := resetTime(s); !got.IsZero() {
			t.Errorf("resetTime(%q) = %v, want zero", s, got)
		}
	}
	if got, want := resetTime("2026-11-15T19:36:37Z"), at("2026-11-15T19:37:00Z"); !got.Equal(want) {
		t.Errorf("resetTime future = %v, want %v", got, want)
	}
}

func TestParseAntigravityEpochResetSentinel(t *testing.T) {
	t.Parallel()
	atNow := time.Date(2026, 11, 8, 19, 30, 35, 0, time.UTC)
	s := parseAntigravity([]byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Claude and GPT models","buckets":[
			{"id":"x-weekly","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},
			{"id":"x-5h","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},
			{"id":"x-custom","window":"custom","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]},
		{"name":"Gemini Models","buckets":[
			{"id":"g-weekly","window":"weekly","remaining_fraction":0.75,"reset_time":"1970-01-01T00:00:00Z"},
			{"id":"g-5h","window":"5h","remaining_fraction":1,"reset_time":"2026-11-08T21:09:58Z"}]}]}}}`), atNow)
	if s.Error != "" || len(s.Accounts) != 1 {
		t.Fatalf("source = %+v", s)
	}
	want := []Window{
		{ID: "claude-gpt/7d", Seconds: Week, UsedPct: 0, ResetsAt: at("2026-11-15T19:31:00Z")},
		{ID: "claude-gpt/5h", Seconds: FiveHours, UsedPct: 0, ResetsAt: at("2026-11-09T00:31:00Z")},
		{ID: "claude-gpt/custom", Seconds: 0, UsedPct: 0},
		{ID: "gemini/7d", Seconds: Week, UsedPct: 25},
		{ID: "gemini/5h", Seconds: FiveHours, UsedPct: 0, ResetsAt: at("2026-11-08T21:10:00Z")},
	}
	if !reflect.DeepEqual(s.Accounts[0].Windows, want) {
		t.Errorf("windows =\n%+v\nwant\n%+v", s.Accounts[0].Windows, want)
	}
}

func TestReadRunsEveryProviderAndMarksMissingTools(t *testing.T) {
	t.Parallel()
	r := &Reader{Home: t.TempDir(), Now: func() time.Time { return now },
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "cswap":
				if strings.Join(args, " ") != "list --json" {
					t.Errorf("cswap %v", args)
				}
				return []byte(cswapJSON), nil
			case "agy":
				return nil, errors.New("exit status 1: not signed in")
			}
			return nil, ErrMissing
		}}
	rep := r.Read(context.Background())
	if !rep.CollectedAt.Equal(now) || len(rep.Sources) != 4 {
		t.Fatalf("report = %+v", rep)
	}
	by := map[string]Source{}
	for _, s := range rep.Sources {
		by[s.Provider] = s
	}
	if len(by[Claude].Accounts) != 3 || by[Claude].Error != "" {
		t.Errorf("claude: %+v", by[Claude])
	}
	if !by[Muse].Missing || !by[Codex].Missing {
		t.Errorf("muse, codex: %+v %+v", by[Muse], by[Codex])
	}
	if by[Antigravity].Missing || !strings.Contains(by[Antigravity].Error, "not signed in") {
		t.Errorf("antigravity: %+v", by[Antigravity])
	}
}

func TestRunFindsToolsInLocalBin(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local/bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "usage-tool-test"), []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/nonexistent")
	out, err := (&Reader{Home: home}).run(context.Background(), "usage-tool-test", "a", "b")
	if err != nil || string(out) != "a b\n" {
		t.Errorf("run = %q, %v", out, err)
	}
	if _, err := (&Reader{Home: home}).run(context.Background(), "no-such-usage-tool"); !errors.Is(err, ErrMissing) {
		t.Errorf("missing tool: %v", err)
	}
}

func TestReadClaudeFallsBackToClaudeAuthStatusWhenCswapMissing(t *testing.T) {
	t.Parallel()
	r := &Reader{Home: t.TempDir(), Now: func() time.Time { return now },
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "cswap" {
				return nil, ErrMissing
			}
			if name == "claude" && strings.Join(args, " ") == "auth status" {
				return []byte(`{"loggedIn":true,"authMethod":"claude.ai","email":"Ada@Example.com","orgId":"org-1","subscriptionType":"max","planTier":"default_claude_max_20x","loginExpiresAt":"2026-12-18T18:16:24Z","storedClaudeAiLogin":true}`), nil
			}
			return nil, ErrMissing
		}}
	s := r.readClaude(context.Background())
	if s.Missing || s.Error != "" || len(s.Accounts) != 1 {
		t.Fatalf("source = %+v", s)
	}
	want := Account{
		ID:             "ada@example.com",
		Label:          "ada@example.com",
		Plan:           "max",
		Active:         true,
		AuthSource:     AuthClaudeCLI,
		ObservedAt:     now,
		LoginExpiresAt: time.Date(2026, 12, 18, 18, 16, 24, 0, time.UTC),
	}
	if !reflect.DeepEqual(s.Accounts[0], want) {
		t.Errorf("account =\n%+v\nwant\n%+v", s.Accounts[0], want)
	}
}

func TestReadClaudeFallbackReportsLoggedOutStoredLogin(t *testing.T) {
	t.Parallel()
	// Real `claude auth status` exits 1 while still printing JSON when signed out.
	r := &Reader{Home: t.TempDir(), Now: func() time.Time { return now },
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "cswap" {
				return nil, ErrMissing
			}
			if name == "claude" {
				return []byte(`{"loggedIn":false,"authMethod":"none","email":"ada@example.com","storedClaudeAiLogin":true}`), errors.New("exit status 1")
			}
			return nil, ErrMissing
		}}
	s := r.readClaude(context.Background())
	if s.Missing || s.Error != "" || len(s.Accounts) != 1 {
		t.Fatalf("source = %+v", s)
	}
	if s.Accounts[0].ID != "ada@example.com" || s.Accounts[0].AuthSource != AuthClaudeCLI || s.Accounts[0].Error != "claude auth status: not logged in" {
		t.Errorf("account = %+v", s.Accounts[0])
	}
}

func TestReadClaudeFallbackMissingWhenNotSignedIn(t *testing.T) {
	t.Parallel()
	// Real `claude auth status` exits 1 with loggedIn:false when never signed in.
	r := &Reader{Home: t.TempDir(), Now: func() time.Time { return now },
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "cswap" {
				return nil, ErrMissing
			}
			if name == "claude" {
				return []byte(`{"loggedIn":false,"authMethod":"none","storedClaudeAiLogin":false}`), errors.New("exit status 1")
			}
			return nil, ErrMissing
		}}
	s := r.readClaude(context.Background())
	if !s.Missing || s.Error != "" || len(s.Accounts) != 0 {
		t.Errorf("source = %+v", s)
	}
}

func TestReadClaudeFallbackReturnsErrorOnNonJSONFailure(t *testing.T) {
	t.Parallel()
	r := &Reader{Home: t.TempDir(), Now: func() time.Time { return now },
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "cswap" {
				return nil, ErrMissing
			}
			if name == "claude" {
				return []byte("boom"), errors.New("exit status 1")
			}
			return nil, ErrMissing
		}}
	s := r.readClaude(context.Background())
	if s.Missing || !strings.Contains(s.Error, "exit status 1") {
		t.Errorf("source = %+v", s)
	}
}

// A devbox's Claude logins are its broker leases (no cswap, no claude auth status): each with its
// slot, the active one, and when the broker's sign-in ends, as auth_source 'broker'. Codex and
// Antigravity read their meters as usual, with their leased token, and say they are leased.
func TestReadBrokerLeases(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	expires := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	leases := []devboxsecrets.Lease{
		{Provider: "claude", Login: "ada@example.com", Slot: 1, Plan: "max", LoginExpiresAt: expires, File: []byte(`{"claudeAiOauth":{"accessToken":"a"}}`)},
		{Provider: "claude", Login: "grace@example.com", Slot: 2, Active: true, LoginExpiresAt: expires, File: []byte(`{"claudeAiOauth":{"accessToken":"b"}}`)},
		{Provider: "antigravity", Login: "agy@example.com", File: []byte(`{"access_token":"c"}`)},
	}
	if _, err := (devboxsecrets.Dir{Path: dir}).Apply(leases, now); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	r := &Reader{Home: t.TempDir(), BrokerDir: dir, Now: func() time.Time { return now }, Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, name)
		mu.Unlock()
		if name == "agy" {
			return []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"weekly","remaining_fraction":0.5,"reset_time":"2026-11-13T11:00:00Z"}]}]}}}`), nil
		}
		return nil, ErrMissing
	}, RunEnv: func(_ context.Context, _ []string, name string, _ ...string) ([]byte, error) {
		if name != "agy" {
			t.Errorf("ran %s with a leased login's env", name)
		}
		return []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"weekly","remaining_fraction":0.5,"reset_time":"2026-11-13T11:00:00Z"}]}]}}}`), nil
	}}
	rep := r.Read(t.Context())
	var claude, agy Source
	for _, s := range rep.Sources {
		switch s.Provider {
		case Claude:
			claude = s
		case Antigravity:
			agy = s
		}
	}
	want := []Account{
		{ID: "ada@example.com", Label: "ada@example.com", Plan: "max", Slot: 1, AuthSource: AuthBroker, ObservedAt: now, LoginExpiresAt: expires,
			Note: "leased from the subscription broker; usage is read on the hosts that hold their own sign-in"},
		{ID: "grace@example.com", Label: "grace@example.com", Slot: 2, Active: true, AuthSource: AuthBroker, ObservedAt: now, LoginExpiresAt: expires,
			Note: "leased from the subscription broker; usage is read on the hosts that hold their own sign-in"},
	}
	if claude.Error != "" || !reflect.DeepEqual(claude.Accounts, want) {
		t.Fatalf("claude = %+v", claude)
	}
	for _, c := range calls {
		if c == "claude" {
			t.Fatalf("read %s on a broker devbox", c)
		}
	}
	if len(agy.Accounts) != 1 || agy.Accounts[0].AuthSource != AuthBroker || agy.Accounts[0].ID != "agy@example.com" {
		t.Fatalf("antigravity = %+v", agy)
	}
	// with no leases the host reads as before
	r.BrokerDir = t.TempDir()
	if s := r.readClaude(t.Context()); !s.Missing {
		t.Fatalf("no leases: %+v", s)
	}
}

// On a long-lived host that also holds broker leases, cswap still meters the logins it holds: a
// leased login it meters keeps its usage and reads as auth_source 'broker'; a leased login it does
// not hold is listed without usage; its own logins not leased stay as they are.
func TestReadBrokerClaudeKeepsTheHostsMeter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := (devboxsecrets.Dir{Path: dir}).Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "ada@example.com", Slot: 1, File: []byte(`{}`)},
		{Provider: "claude", Login: "someone@example.com", Slot: 2, File: []byte(`{}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	r := &Reader{Home: t.TempDir(), BrokerDir: dir, Now: func() time.Time { return now }, Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "cswap" {
			return []byte(cswapJSON), nil
		}
		return nil, ErrMissing
	}}
	s := r.readClaude(t.Context())
	got := map[string]Account{}
	for _, a := range s.Accounts {
		got[a.ID] = a
	}
	if a := got["ada@example.com"]; a.AuthSource != AuthBroker || len(a.Windows) != 3 {
		t.Fatalf("leased and metered: %+v", a)
	}
	if a := got["someone@example.com"]; a.AuthSource != AuthBroker || len(a.Windows) != 0 {
		t.Fatalf("leased only: %+v", a)
	}
	if a := got["grace@example.com"]; a.AuthSource != AuthCswap || len(a.Windows) != 1 {
		t.Fatalf("own login: %+v", a)
	}
}

// Every leased Codex login is metered with its own leased token, not only ~/.codex's.
func TestReadCodexMetersEveryLeasedLogin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := (devboxsecrets.Dir{Path: dir}).Apply([]devboxsecrets.Lease{
		{Provider: "codex", Login: "ada@example.com", File: []byte(`{"tokens":{"access_token":"tok","account_id":"acct-1"}}`)},
		{Provider: "codex", Login: "someone@example.com", File: []byte(`{"tokens":{"access_token":"tok2","account_id":"acct-2"}}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Authorization")] = true
		mu.Unlock()
		body := codexJSON
		if r.Header.Get("Authorization") == "Bearer tok2" {
			body = strings.Replace(strings.Replace(codexJSON, "Ada@example.com", "someone@example.com", 1), "acct-1", "acct-2", 1)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	r := &Reader{Home: writeCodexHome(t), BrokerDir: dir, CodexURL: srv.URL, Now: func() time.Time { return now }}
	s := r.readCodex(t.Context())
	if len(s.Accounts) != 2 || !seen["Bearer tok"] || !seen["Bearer tok2"] {
		t.Fatalf("accounts %+v, tokens sent %v", s.Accounts, seen)
	}
	if !s.Accounts[0].Active || s.Accounts[1].Active {
		t.Errorf("want only host login active, got %+v", s.Accounts)
	}
}

// On a host holding some leases beside its own sign-ins, only the leased logins read as
// auth_source 'broker' (every one active at once); cswap's and ~/.codex's own logins keep theirs,
// so balancing never hands an agent a login the host cannot start on a lease.
func TestReadMarksOnlyLeasedLoginsBroker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := (devboxsecrets.Dir{Path: dir}).Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "ada@example.com", Slot: 1, File: []byte(`{}`)},
		{Provider: "codex", Login: "someone@example.com", File: []byte(`{"tokens":{"access_token":"tok2","account_id":"acct-2"}}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := codexJSON
		if r.Header.Get("Authorization") == "Bearer tok2" {
			body = strings.Replace(strings.Replace(codexJSON, "Ada@example.com", "someone@example.com", 1), "acct-1", "acct-2", 1)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	r := &Reader{Home: writeCodexHome(t), BrokerDir: dir, CodexURL: srv.URL, Now: func() time.Time { return now },
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "cswap" {
				return []byte(cswapJSON), nil
			}
			return nil, ErrMissing
		}}
	got := map[string]string{}
	for _, s := range r.Read(t.Context()).Sources {
		for _, a := range s.Accounts {
			got[s.Provider+" "+a.ID] = a.AuthSource
		}
	}
	want := map[string]string{
		"claude ada@example.com": AuthBroker, "claude grace@example.com": AuthCswap, "claude linus@example.com": AuthCswap,
		"codex someone@example.com": AuthBroker, "codex ada@example.com": AuthCodex,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q (all %v)", k, got[k], v, got)
		}
	}
}

// Each leased Antigravity login is metered under its own name, by agy run with that login's HOME;
// the host's own agy sign-in stays "default" (agy_cli) when it holds one, and a devbox, whose
// ~/.gemini token is only a link to its lease, reads no "default" at all.
func TestReadAntigravityPerLeasedLogin(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	dir := t.TempDir()
	d := devboxsecrets.Dir{Path: dir, Home: home}
	if _, err := d.Apply([]devboxsecrets.Lease{
		{Provider: "antigravity", Login: "first@example.com", File: []byte(`{"access_token":"g1"}`)},
		{Provider: "antigravity", Login: "second@example.com", File: []byte(`{"access_token":"g2"}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	usageJSON := []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"weekly","remaining_fraction":0.5,"reset_time":"2026-11-13T11:00:00Z"}]}]}}}`)
	var mu sync.Mutex
	homes := map[string]bool{}
	r := &Reader{Home: home, BrokerDir: dir, Now: func() time.Time { return now },
		Run: func(context.Context, string, ...string) ([]byte, error) { return usageJSON, nil },
		RunEnv: func(_ context.Context, env []string, name string, _ ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			for _, kv := range env {
				if h, ok := strings.CutPrefix(kv, "HOME="); ok {
					homes[h] = true
				}
			}
			return usageJSON, nil
		}}
	ids := func() map[string]string {
		out := map[string]string{}
		for _, a := range r.readAntigravity(t.Context()).Accounts {
			out[a.ID] = a.AuthSource
			if len(a.Windows) == 0 {
				t.Errorf("%s: no windows", a.ID)
			}
		}
		return out
	}
	// no own sign-in on this host: the two leases only
	if got := ids(); len(got) != 2 || got["first@example.com"] != AuthBroker || got["second@example.com"] != AuthBroker {
		t.Fatalf("leased only: %v", got)
	}
	if len(homes) != 2 || !homes[filepath.Join(dir, "agy", "first@example.com", "home")] {
		t.Fatalf("homes %v", homes)
	}
	// a long-lived host's own grant reads as before, and leased logins do not claim active alongside it
	own := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(own), 0o700)
	_ = os.WriteFile(own, []byte(`{}`), 0o600)
	withOwn := r.readAntigravity(t.Context()).Accounts
	if len(withOwn) != 3 || withOwn[0].ID != "default" || withOwn[0].AuthSource != AuthAntigravity {
		t.Fatalf("with own: %+v", withOwn)
	}
	for _, a := range withOwn {
		if want := a.ID == "default"; a.Active != want {
			t.Errorf("with own: %s active = %v, want %v", a.ID, a.Active, want)
		}
	}
	// a devbox's link to its lease is no sign-in of its own, and at most one leased login is active
	_ = os.Remove(own)
	_ = os.Symlink(filepath.Join(dir, devboxsecrets.AntigravityFile), own)
	leasedOnly := r.readAntigravity(t.Context()).Accounts
	if len(leasedOnly) != 2 {
		t.Fatalf("devbox link: %+v", leasedOnly)
	}
	activeCount := 0
	for _, a := range leasedOnly {
		if a.Active {
			activeCount++
		}
	}
	if activeCount != 1 {
		t.Errorf("devbox link active count = %d, want 1 (%+v)", activeCount, leasedOnly)
	}
}

// proxyEnvFor is a devbox's agent proxy env (hostclient.AgentProxyEnv's shape), proxy at addr.
func proxyEnvFor(addr string) map[string]string {
	return map[string]string{"HTTPS_PROXY": addr, "https_proxy": addr, "HTTP_PROXY": addr, "http_proxy": addr,
		"grpc_proxy": addr, "NODE_USE_ENV_PROXY": "1", "NO_PROXY": "localhost,github.com", "no_proxy": "localhost,github.com"}
}

// On a devbox the host's own meters reach the providers through the agent proxy too: the Codex
// meter, for the host's login and every leased one, is sent through it, never direct.
func TestReadCodexMeterGoesThroughTheProxy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := (devboxsecrets.Dir{Path: dir}).Apply([]devboxsecrets.Lease{
		{Provider: "codex", Login: "someone@example.com", File: []byte(`{"tokens":{"access_token":"tok2","account_id":"acct-2"}}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var via []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		via = append(via, r.Host+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		body := codexJSON
		if r.Header.Get("Authorization") == "Bearer tok2" {
			body = strings.Replace(strings.Replace(codexJSON, "Ada@example.com", "someone@example.com", 1), "acct-1", "acct-2", 1)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer proxy.Close()
	r := &Reader{Home: writeCodexHome(t), BrokerDir: dir, CodexURL: "http://meter.example.com/backend-api/wham/usage",
		Now: func() time.Time { return now }, ProxyEnv: proxyEnvFor(proxy.URL)}
	s := r.readCodex(t.Context())
	mu.Lock()
	defer mu.Unlock()
	if len(s.Accounts) != 2 || len(via) != 2 {
		t.Fatalf("accounts %+v (%s), through the proxy %v", s.Accounts, s.Error, via)
	}
	for _, v := range via {
		if !strings.HasPrefix(v, "meter.example.com Bearer ") {
			t.Errorf("proxied request %q", v)
		}
	}
}

// ...and every tool the reader runs (agy for the host's own sign-in and each leased login, cswap,
// claude, muse) runs with the proxy env, beside a leased login's HOME.
func TestReadRunsEveryToolWithTheProxyEnv(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	dir := t.TempDir()
	if _, err := (devboxsecrets.Dir{Path: dir, Home: home}).Apply([]devboxsecrets.Lease{
		{Provider: "antigravity", Login: "first@example.com", File: []byte(`{"access_token":"g1"}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	// the host's own agy sign-in as well
	own := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "antigravity-oauth-token"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const proxy = "http://192.0.2.10:3128"
	var mu sync.Mutex
	ran := map[string][]string{}
	r := &Reader{Home: home, BrokerDir: dir, Now: func() time.Time { return now }, ProxyEnv: proxyEnvFor(proxy),
		Run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			ran[name] = append(ran[name], "no env")
			return nil, ErrMissing
		},
		RunEnv: func(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			ran[name] = append(ran[name], strings.Join(env, " "))
			return nil, ErrMissing
		}}
	r.Read(t.Context())
	_, _ = r.SwitchClaude(t.Context(), "ada@example.com")
	mu.Lock()
	defer mu.Unlock()
	for _, tool := range []string{"agy", "cswap", "claude", "muse"} {
		if len(ran[tool]) == 0 {
			t.Errorf("%s never ran: %v", tool, ran)
		}
		for _, env := range ran[tool] {
			for _, want := range []string{"HTTPS_PROXY=" + proxy, "https_proxy=" + proxy, "NO_PROXY=localhost,github.com", "NODE_USE_ENV_PROXY=1"} {
				if !strings.Contains(" "+env+" ", " "+want+" ") {
					t.Errorf("%s ran without %s: %q", tool, want, env)
				}
			}
		}
	}
	if n := len(ran["agy"]); n != 2 {
		t.Errorf("agy ran %d times, want the host's own and the leased login's: %v", n, ran["agy"])
	}
	leased := false
	for _, env := range ran["agy"] {
		leased = leased || strings.Contains(env, "HOME="+filepath.Join(dir, "agy", "first@example.com", "home"))
	}
	if !leased {
		t.Errorf("the leased agy login lost its HOME: %v", ran["agy"])
	}
}

// On a host whose agents reach a provider through Intelligence's gateway (its client gateway is
// set up for it), the host's own sign-in for that provider is not what its agents use: the reader
// never runs cswap, `claude auth status` or agy for it and never sends ~/.codex's token to the
// meter, so an expired local sign-in raises nothing. The source says it is on the gateway; a
// provider not on the gateway (muse here) reads as before.
func TestReadLeavesGatewayRoutedLoginsAlone(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var ran []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("metered codex with %q", r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	r := &Reader{Home: writeCodexHome(t), CodexURL: srv.URL, Now: func() time.Time { return now },
		GatewayProviders: func() []string { return []string{Antigravity, Claude, Codex} },
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			mu.Lock()
			ran = append(ran, name)
			mu.Unlock()
			if name == "muse" {
				return nil, errors.New("exit status 1: no_allowance")
			}
			return []byte(cswapJSON), nil
		}}
	rep := r.Read(t.Context())
	for _, s := range rep.Sources {
		onGateway := s.Provider != Muse
		if s.Gateway != onGateway || (onGateway && (s.Missing || s.Error != "" || len(s.Accounts) != 0)) {
			t.Errorf("%s: %+v", s.Provider, s)
		}
	}
	if !slices.Equal(ran, []string{"muse"}) {
		t.Fatalf("ran %v, want only muse", ran)
	}
}

// Leased broker logins are the gateway's own logins, not the host's: on a gateway-routed host they
// are still listed (and metered with their own leased tokens), but the host's own sign-ins beside
// them are not.
func TestReadGatewayRoutedKeepsLeasedLogins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	home := writeCodexHome(t)
	if _, err := (devboxsecrets.Dir{Path: dir, Home: home}).Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "ada@example.com", Slot: 1, Active: true, File: []byte(`{}`)},
		{Provider: "codex", Login: "someone@example.com", File: []byte(`{"tokens":{"access_token":"tok2","account_id":"acct-2"}}`)},
		{Provider: "antigravity", Login: "agy@example.com", File: []byte(`{"access_token":"g"}`)},
	}, now); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(own), 0o700)
	_ = os.WriteFile(own, []byte(`{}`), 0o600)
	usageJSON := []byte(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"weekly","remaining_fraction":0.5,"reset_time":"2026-11-13T11:00:00Z"}]}]}}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok2" {
			t.Errorf("metered the host's own codex login")
		}
		_, _ = w.Write([]byte(strings.Replace(strings.Replace(codexJSON, "Ada@example.com", "someone@example.com", 1), "acct-1", "acct-2", 1)))
	}))
	defer srv.Close()
	r := &Reader{Home: home, BrokerDir: dir, CodexURL: srv.URL, Now: func() time.Time { return now },
		GatewayProviders: func() []string { return []string{Antigravity, Claude, Codex} },
		Run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name != "muse" {
				t.Errorf("ran the host's own %s", name)
			}
			return nil, ErrMissing
		},
		RunEnv: func(_ context.Context, _ []string, name string, _ ...string) ([]byte, error) { return usageJSON, nil }}
	got := map[string]string{}
	for _, s := range r.Read(t.Context()).Sources {
		if s.Provider != Muse && !s.Gateway {
			t.Errorf("%s not marked as on the gateway", s.Provider)
		}
		for _, a := range s.Accounts {
			got[s.Provider+" "+a.ID] = a.AuthSource
		}
	}
	want := map[string]string{"claude ada@example.com": AuthBroker, "codex someone@example.com": AuthBroker, "antigravity agy@example.com": AuthBroker}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("accounts %v, want %v", got, want)
	}
}
