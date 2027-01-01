package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// A start error naming a provider the host's daemon has disabled or lacks is permanent there; a
// transient one (a daemon down, a provider whose CLI is briefly unavailable) is not.
func TestMissingProvider(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]string{
		"agent.create.request: Provider 'antigravity' is disabled": "antigravity",
		"Provider 'antigravity' is not installed":                  "antigravity",
		`provider "codex" is not enabled on this daemon`:           "codex",
		"unknown provider 'Claude'":                                "claude",
		"daemon unavailable":                                       "",
		"provider unavailable":                                     "",
		"spawn agy ENOENT":                                         "",
		"temporary error":                                          "",
	} {
		if got := missingProvider(msg); got != want {
			t.Errorf("missingProvider(%q) = %q, want %q", msg, got, want)
		}
	}
}

// A host keeps the last refusal of each provider. It stands until the daemon restarts or reports that provider another way.
func TestAHostsRefusalsStandByProvider(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(provider string) string {
		t.Helper()
		why, err := hostModelReason(ctx, tx, "host-1", modelNeed{Provider: provider})
		if err != nil {
			t.Fatal(err)
		}
		if _, msg, ok := strings.Cut(why, "refused provider "); ok {
			return msg
		}
		return ""
	}
	at := time.Date(2026, 12, 31, 0, 0, 0, 123456789, time.UTC)
	exec(`INSERT INTO hosts (name, last_seen, started_at, state, providers) VALUES ('host-1', $1, $1, '{"probe": {"running": true}}',
		'[{"name": "claude", "note": null, "models": [{"id": "m"}]}, {"name": "codex", "models": [{"id": "m"}]}]')`, at)
	for _, r := range [][2]string{{"claude", "first"}, {"claude", "is\noff"}, {"codex", "is missing"}, {"grok", "is unknown"}} {
		if err := recordProviderRefusal(ctx, tx, "host-1", r[0], r[1], at); err != nil {
			t.Fatal(err)
		}
	}
	for provider, want := range map[string]string{"claude": "(is off)", "codex": "(is missing)", "grok": "(is unknown)"} {
		if got := refused(provider); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %s", provider, got, want)
		}
	}
	exec(`UPDATE hosts SET providers = jsonb_set(providers, '{0,note}', '"on"')`)
	if c, x := refused("claude"), refused("codex"); c != "" || x == "" {
		t.Errorf("after claude is reported another way: claude %q, codex %q", c, x)
	}
	exec(`UPDATE hosts SET started_at = started_at + interval '1 second'`)
	if x, g := refused("codex"), refused("grok"); x != "" || g != "" {
		t.Errorf("after the daemon restarted: codex %q, grok %q", x, g)
	}
	var probe bool
	if err := tx.QueryRow(ctx, `SELECT (state->'probe'->>'running')::boolean FROM hosts`).Scan(&probe); err != nil || !probe {
		t.Errorf("the host's probe is gone: %v, %v", probe, err)
	}
}
