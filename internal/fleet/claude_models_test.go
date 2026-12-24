package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func modelIDs(models []hostclient.Model) []string {
	ids := []string{}
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids
}

// PermanentClaudeModels lists each Claude model the account's permanent hosts offered in the last
// day once, with every thinking level one of them gives it. Burst boxes, archived and long-silent
// hosts, other accounts' hosts and other providers' models do not count.
func TestPermanentClaudeModels(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var account, other int64
	for name, id := range map[string]*int64{"test": &account, "other": &other} {
		if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ($1, '-', $1 || '_role') RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	host := func(name string, account int64, seen time.Time, providers string) {
		t.Helper()
		exec(`INSERT INTO hosts (name, last_seen, client_version, providers) VALUES ($1, $2, 'v2', $3::text::jsonb)`, name, seen, providers)
		exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $1 || '-h', now())`, name, account)
	}
	claude := func(models string) string {
		return `[{"name":"claude","available":true,"models":[` + models + `]}]`
	}
	models := func() []hostclient.Model {
		t.Helper()
		out, err := PermanentClaudeModels(ctx, d.Owner, account, now)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	host("burst-1", account, now, claude(`{"id":"claude-burst"}`))
	exec(`UPDATE hosts SET ephemeral = true WHERE name = 'burst-1'`)
	host("old-1", account, now, claude(`{"id":"claude-archived"}`))
	exec(`UPDATE hosts SET archived_at = now() WHERE name = 'old-1'`)
	host("silent-1", account, now.Add(-25*time.Hour), claude(`{"id":"claude-silent"}`))
	host("theirs-1", other, now, claude(`{"id":"claude-theirs"}`))
	if got := models(); len(got) != 0 {
		t.Fatalf("models with no permanent host = %+v, want none", got)
	}

	host("host-1", account, now, `[
		{"name":"claude","available":true,"models":[
			{"id":"claude-opus-5-6","label":"Opus 5.6","description":"Newest","thinking":["low","medium"],"defaultThinking":"medium"},
			{"id":"claude-plain"}]},
		{"name":"codex","available":true,"models":[{"id":"gpt-x"}]}]`)
	host("host-2", account, now.Add(-time.Hour), claude(`{"id":"claude-opus-5-6","label":"Other","thinking":["medium","high"],"defaultThinking":"high"},{"id":"claude-second"}`))
	got := models()
	if ids := modelIDs(got); !slices.Equal(ids, []string{"claude-opus-5-6", "claude-plain", "claude-second"}) {
		t.Fatalf("models = %v", ids)
	}
	if m := got[0]; m.Label != "Opus 5.6" || m.Description != "Newest" || m.DefaultThinking != "medium" || !slices.Equal(m.Thinking, []string{"low", "medium", "high"}) {
		t.Errorf("claude-opus-5-6 = %+v", m)
	}

	// A container gets them only on a host that runs the server's version: an older host client
	// refuses a command with a field it does not know, and the run would never start.
	for _, c := range []struct {
		host, version string
		want          int
	}{{"host-1", "v2", 3}, {"burst-1", "v2", 3}, {"host-1", "v3", 0}, {"host-1", "", 0}, {"nowhere", "v2", 0}} {
		got, err := ContainerClaudeModels(ctx, d.Owner, account, c.host, c.version, now)
		if err != nil || len(got) != c.want {
			t.Errorf("on %s with the server at %q: %d models (%v), want %d", c.host, c.version, len(got), err, c.want)
		}
	}
}
