package settings

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func ptr[T any](v T) *T { return &v }

var (
	hex  = strings.Repeat("0123456789abcdef", 4)
	id   = "00000000-0000-4000-8000-00000000000a"
	may5 = time.Date(2027, 5, 5, 10, 0, 0, 0, time.UTC)
)

func account(t *testing.T, d dbtest.DB, name string) (id int64) {
	t.Helper()
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO accounts (username, password_hash, role_name) VALUES ($1, 'x', $1 || '_reader') RETURNING id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func stored(t *testing.T, d dbtest.DB, scope, key string) (value, by string, at time.Time) {
	t.Helper()
	if err := d.Owner.QueryRow(t.Context(), `SELECT value::text, updated_by, updated_at FROM settings WHERE scope = $1 AND key = $2`, scope, key).Scan(&value, &by, &at); err != nil {
		t.Fatalf("%s/%s: %v", scope, key, err)
	}
	return value, by, at.UTC()
}

// Every kind of row comes back as it was saved, for its own account alone, and a field nobody set is null.
func TestEachKindComesBackAsItWasSaved(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ann, bob := account(t, d, "ann"), account(t, d, "bob")
	for _, tt := range []struct {
		account    int64
		v          Value
		empty      Value // what Get fills: nothing but what names the row
		scope, key string
		value      string // as SQL reads it
	}{
		{Server, &Provider{Name: "claude", Enabled: true}, &Provider{Name: "claude"}, "provider", "claude", `{"enabled": true}`},
		{Server, &DevboxServerLimits{MonthlyUSD: 50, BoxUSD: 2.1, MaxActive: ptr(1)}, &DevboxServerLimits{}, "devbox", "server_limits", `{"box_usd": 2.1, "max_active": 1, "monthly_usd": 50}`},
		{ann, &DevboxLimits{BoxUSD: ptr(5.25), AutoApprove: true}, &DevboxLimits{}, "devbox", "limits", `{"box_usd": 5.25, "max_active": null, "monthly_usd": null, "auto_approve": true}`},
		{ann, &DevboxQuoteDefaults{Locations: []string{"fsn1"}}, &DevboxQuoteDefaults{}, "devbox", "quote_defaults", `{"min_cpus": null, "locations": ["fsn1"], "min_ram_gib": null, "prefer_fast": null, "max_hourly_usd": null}`},
		{ann, &DevboxDeviceIDs{hex, hex, id, id}, &DevboxDeviceIDs{}, "devbox", "device_ids", ""},
		{ann, &DevboxWork{WorkflowID: id, Repository: "acme/app"}, &DevboxWork{WorkflowID: id, Repository: "acme/app"}, "devbox_work", id + "/acme/app", `{"repository": "acme/app", "workflow_id": "` + id + `"}`},
		{ann, &BotWakes{}, &BotWakes{Paused: true}, "channels", "bot_wakes", `{"paused": false}`},
		{ann, &OwnerTimeZone{TimeZone: "Europe/Berlin"}, &OwnerTimeZone{}, "owner", "time_zone", `{"time_zone": "Europe/Berlin"}`},
	} {
		if found, err := Get(t.Context(), d.Owner, tt.account, tt.empty); err != nil || found {
			t.Errorf("%s/%s with no row: %#v, found %t, %v", tt.scope, tt.key, tt.empty, found, err)
		}
		if w, ok := tt.empty.(*BotWakes); ok && !w.Paused {
			t.Error("Get changed the default where there is no row")
		}
		if err := Put(t.Context(), d.Owner, tt.account, tt.v, "ann", may5); err != nil {
			t.Fatal(err)
		}
		if found, err := Get(t.Context(), d.Owner, tt.account, tt.empty); err != nil || !found || !reflect.DeepEqual(tt.empty, tt.v) {
			t.Errorf("%s/%s = %#v, found %t, %v; want %#v", tt.scope, tt.key, tt.empty, found, err, tt.v)
		}
		if value, by, at := stored(t, d, tt.scope, tt.key); tt.value != "" && value != tt.value || by != "ann" || !at.Equal(may5) {
			t.Errorf("%s/%s holds %s by %s at %s, want %s", tt.scope, tt.key, value, by, at, tt.value)
		}
		if tt.account == ann {
			if found, err := Get(t.Context(), d.Owner, bob, tt.empty); err != nil || found {
				t.Errorf("bob has ann's %s/%s (%v)", tt.scope, tt.key, err)
			}
		}
	}
}

// What the old tables refused, no writer saves.
func TestAValueOutOfItsRulesIsNotSaved(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ann := account(t, d, "ann")
	for _, tt := range []struct {
		account int64
		bad     Value
	}{
		{Server, Provider{}},
		{ann, DevboxLimits{MonthlyUSD: ptr(0.0)}},
		{ann, DevboxLimits{MonthlyUSD: ptr(-1.0)}},
		{ann, DevboxLimits{BoxUSD: ptr(math.NaN())}},
		{ann, DevboxLimits{BoxUSD: ptr(math.Inf(1))}},
		{ann, DevboxLimits{MaxActive: ptr(0)}},
		{ann, DevboxLimits{MaxActive: ptr(MaxActiveDevboxes + 1)}},
		{ann, DevboxQuoteDefaults{MinRAMGiB: ptr(0)}},
		{ann, DevboxQuoteDefaults{MinCPUs: ptr(0)}},
		{ann, DevboxQuoteDefaults{MaxHourlyUSD: ptr(0.0)}},
		{ann, DevboxQuoteDefaults{Locations: []string{}}},
		{ann, DevboxDeviceIDs{hex, hex[:63], id, id}},
		{ann, DevboxDeviceIDs{hex, hex, id, "00000000-0000-1000-8000-00000000000a"}},
		{ann, DevboxWork{WorkflowID: "Factory", Repository: "acme/app"}},
		{ann, DevboxWork{WorkflowID: id, Repository: "Acme/app"}},
		{ann, DevboxWork{WorkflowID: id, Repository: "acme/app/x"}},
		{ann, OwnerTimeZone{}},
		// An account's row is never the server's, which every account could read, nor the server's an account's.
		{Server, BotWakes{}},
		{ann, Provider{Name: "claude"}},
	} {
		if err := Put(t.Context(), d.Owner, tt.account, tt.bad, "", may5); err == nil {
			t.Errorf("account %d: %#v was saved", tt.account, tt.bad)
		}
	}
	if _, err := Get(t.Context(), d.Owner, Server, &BotWakes{}); err == nil {
		t.Error("an account's setting was looked for with no account")
	}
}

// Two writers that each change one field both keep their change, whoever comes first.
func TestPutFieldLeavesTheOtherFields(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ann := account(t, d, "ann")
	// The first has read no row, and makes it.
	if err := PutField(t.Context(), d.Owner, ann, DevboxLimits{MaxActive: ptr(3)}, "max_active", "ann", may5); err != nil {
		t.Fatal(err)
	}
	first, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(context.Background()) }()
	if err := PutField(t.Context(), first, ann, DevboxLimits{MonthlyUSD: ptr(20.0)}, "monthly_usd", "ann", may5); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() { // it waits for the row, and read nothing of what the first does
		second <- PutField(t.Context(), d.Owner, ann, DevboxLimits{AutoApprove: true}, "auto_approve", "bot", may5.Add(time.Hour))
	}()
	for waiting := false; !waiting; time.Sleep(time.Millisecond) {
		if err := d.Owner.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	var got DevboxLimits
	if _, err := Get(t.Context(), d.Owner, ann, &got); err != nil || !reflect.DeepEqual(got, DevboxLimits{MonthlyUSD: ptr(20.0), MaxActive: ptr(3), AutoApprove: true}) {
		t.Errorf("limits = %#v, %v", got, err)
	}
	// Clearing one sets it to null, and no other.
	if err := PutField(t.Context(), d.Owner, ann, DevboxLimits{}, "monthly_usd", "cat", may5); err != nil {
		t.Fatal(err)
	}
	if value, by, _ := stored(t, d, "devbox", "limits"); value != `{"box_usd": null, "max_active": 3, "monthly_usd": null, "auto_approve": true}` || by != "cat" {
		t.Errorf("limits = %s by %s", value, by)
	}
}

func TestAddPutChangedAndDelete(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ann := account(t, d, "ann")
	for i, want := range []bool{true, false} {
		if added, err := Add(t.Context(), d.Owner, ann, BotWakes{Paused: i == 0}, "", may5); err != nil || added != want {
			t.Errorf("add %d: %t, %v", i, added, err)
		}
	}
	if value, _, _ := stored(t, d, "channels", "bot_wakes"); value != `{"paused": true}` {
		t.Errorf("the second add changed it to %s", value)
	}
	limits := DevboxServerLimits{MonthlyUSD: 50, BoxUSD: 2.5, MaxActive: ptr(1)}
	for hour, v := range []DevboxServerLimits{limits, limits, {MonthlyUSD: 60, BoxUSD: 2.5, MaxActive: ptr(1)}} {
		if err := PutChanged(t.Context(), d.Owner, Server, v, "", may5.Add(time.Duration(hour)*time.Hour)); err != nil {
			t.Fatal(err)
		}
		_, _, at := stored(t, d, "devbox", "server_limits")
		if want := may5.Add(time.Duration(hour/2*2) * time.Hour); !at.Equal(want) {
			t.Errorf("write %d: changed at %s, want %s", hour, at, want)
		}
	}
	for i, want := range []bool{true, false} {
		if gone, err := Delete(t.Context(), d.Owner, ann, BotWakes{}); err != nil || gone != want {
			t.Errorf("delete %d: %t, %v", i, gone, err)
		}
	}
}

// Lock keeps the row from a writer until its transaction ends.
func TestLockHoldsTheRow(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ann := account(t, d, "ann")
	if err := Put(t.Context(), d.Owner, ann, BotWakes{Paused: true}, "", may5); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), d.Owner, func(tx pgx.Tx) error {
		if _, err := Lock(t.Context(), tx, ann, &BotWakes{}); err != nil {
			return err
		}
		_, err := d.Owner.Exec(t.Context(), `SET lock_timeout = '50ms'; UPDATE settings SET value = '{}' WHERE scope = 'channels'`)
		if err == nil || !strings.Contains(err.Error(), "lock timeout") {
			t.Errorf("another writer got the row: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// ProvidersOffSQL names the providers that are off for the whole server, and nothing else.
func TestProvidersOff(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ann := account(t, d, "ann")
	for name, enabled := range map[string]bool{"muse": true, "gemini": true, "antigravity": true, "claude": false, "codex": true} {
		if err := Put(t.Context(), d.Owner, Server, Provider{Name: name, Enabled: enabled}, "", may5); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO settings (account_id, scope, key, value) VALUES ($1, 'provider', 'codex', '{"enabled": false}'), (NULL, 'devbox', 'pi', '{"enabled": false}')`, ann); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Owner.Query(t.Context(), ProvidersOffSQL)
	if err != nil {
		t.Fatal(err)
	}
	if off, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !reflect.DeepEqual(off, []string{"claude"}) {
		t.Errorf("off: %v, %v", off, err)
	}
}
