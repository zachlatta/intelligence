package subbroker

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/usage"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (f *fixture) groupSQL(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.d.Owner.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) checkGroups(t *testing.T, query string, want string) {
	t.Helper()
	var got string
	if err := f.d.Owner.QueryRow(t.Context(), query).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("got %q, want %q for %s", got, want, query)
	}
}

func (f *fixture) groupReading(t *testing.T, login string, windows ...string) {
	t.Helper()
	now := time.Now()
	a := usage.Account{ID: login, AuthSource: usage.AuthBroker, Active: true}
	for _, w := range windows {
		a.Windows = append(a.Windows, usage.Window{ID: w, Seconds: 604800, UsedPct: 12, ResetsAt: now.Add(72 * time.Hour)})
	}
	rep := usage.Report{Sources: []usage.Source{{Provider: Claude, Accounts: []usage.Account{a}}}}
	if err := fleet.New(f.d.Owner).RecordUsage(t.Context(), "devbox-1", rep, now); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) groupHost(t *testing.T) {
	f.groupSQL(t, `INSERT INTO hosts(name,last_seen,connected,providers) VALUES
		('devbox-1',now(),true,'[{"name":"claude","available":true,"models":[{"id":"alpha"},{"id":"beta"}]}]')`)
}

func TestGroupLoginDisabledAndRemoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := audit.WithActor(t.Context(), audit.Actor{Kind: audit.ActorBrowser})
	f.groupHost(t)
	f.groupReading(t, claudeA, "7d")
	f.groupSQL(t, `INSERT INTO model_groups(account_id,name,token) SELECT account_id,'Solo','solo_model' FROM host_keys;
		INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
		SELECT account_id,id,0,'claude','alpha','','first@example.com','7d' FROM model_groups`)
	var id string
	if err := f.reader.QueryRow(ctx, "SELECT id::text FROM broker_provider_logins WHERE provider='claude'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	e := workflow.NewEngine(f.d.Owner, time.Now)
	check := func(want bool) {
		t.Helper()
		got, err := e.SuggestGroupModel(ctx, f.acct, "session", workflow.ModelRequest{Group: "solo_model", Host: "devbox-1"})
		if err != nil || got.Eligible != want || (want && got.Login != claudeA) {
			t.Errorf("suggestion %+v, %v, want eligible %v", got, err, want)
		}
	}
	check(true)
	for _, enabled := range []bool{false, true} {
		if _, err := f.broker.SetEnabled(ctx, f.acct, id, enabled); err != nil {
			t.Fatal(err)
		}
		check(enabled)
		if !enabled {
			f.groupSQL(t, "UPDATE usage_sources SET auth_source='claude_cli' WHERE account=$1", claudeA)
			check(true) // An independent sign-in on the host.
			f.groupSQL(t, "UPDATE usage_sources SET gateway=true WHERE account=''")
			check(false) // A previous local sign-in cannot be used through the gateway.
			f.groupSQL(t, "UPDATE usage_sources SET gateway=false WHERE account=''")
			f.groupSQL(t, "UPDATE usage_sources SET auth_source='broker' WHERE account=$1", claudeA)
		}
		f.checkGroups(t, "SELECT count(*)::text FROM model_group_members WHERE enabled", "1")
	}
	// Refusing the group audit must roll back both the members and the login.
	f.groupSQL(t, "ALTER TABLE audit_events ADD CONSTRAINT reject_change CHECK (object_type <> 'model_group')")
	if err := f.broker.Remove(ctx, f.acct, id); err == nil {
		t.Fatal("removed login without group audit")
	}
	f.checkGroups(t, "SELECT count(*)::text FROM broker_provider_logins WHERE provider='claude'", "1")
	f.checkGroups(t, "SELECT count(*)::text FROM model_group_members", "1")
	f.groupSQL(t, "ALTER TABLE audit_events DROP CONSTRAINT reject_change")
	if err := f.broker.Remove(ctx, f.acct, id); err != nil {
		t.Fatal(err)
	}
	f.checkGroups(t, "SELECT count(*)::text FROM model_group_members", "0")
	f.checkGroups(t, "SELECT revision::text FROM model_groups WHERE deleted_at IS NULL", "2")
	f.checkGroups(t, `SELECT count(*)::text FROM audit_events WHERE actor_kind='server' AND object_type='model_group'
		AND summary->>'reason' LIKE '%removed%'`, "1")
	check(false)
}

func TestGroupGatewayOnlyOwnerEdit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.groupHost(t)
	f.groupSQL(t, `INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude',$1,now(),now())`, claudeA)
	f.groupSQL(t, `INSERT INTO usage_readings(provider,account,window_id,window_seconds,first_observed,last_observed,used_pct,source)
		VALUES ('claude',$1,'7d',604800,now(),now(),10,'gateway')`, claudeA)
	_, err := workflow.NewEngine(f.d.Owner, time.Now).SaveModelGroup(t.Context(), f.acct, "", workflow.ModelGroup{Name: "Example",
		Members: []workflow.ModelMember{{Provider: Claude, Model: "alpha", Login: claudeA, LongWindow: "7d", Enabled: false}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGroupLoginBackfill(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_broker_model_groups.sql")
	f := &fixture{d: d}
	f.groupSQL(t, `INSERT INTO accounts(username,password_hash,role_name) VALUES ('example','-','example_role');
		INSERT INTO broker_provider_logins(account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at)
		SELECT id,'claude',login,'\x00',now()+interval '1 hour',now(),now() FROM accounts
		CROSS JOIN (VALUES ('first@example.com'),('second@example.com')) v(login);
		INSERT INTO usage_accounts(provider,account,first_seen,last_seen) SELECT provider,login,now(),now() FROM broker_provider_logins;
		INSERT INTO usage_readings(provider,account,window_id,window_seconds,first_observed,last_observed,used_pct,source)
		SELECT provider,login,'7d',604800,now(),now(),10,'gateway' FROM broker_provider_logins;
		INSERT INTO model_groups(account_id,name,token) SELECT id,'Sample','sample_model' FROM accounts;
		INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
		SELECT account_id,id,0,'claude','alpha','','first@example.com','7d' FROM model_groups`)
	if err := db.Migrate(t.Context(), d.Owner); err != nil {
		t.Fatal(err)
	}
	f.checkGroups(t, `SELECT login FROM broker_provider_logins WHERE model_group_pending IS NULL`, claudeB)
	f.joinGroups(t)
	f.checkGroups(t, `SELECT string_agg(login,',' ORDER BY position) FROM model_group_members`, claudeA+","+claudeB)
	f.checkGroups(t, `SELECT count(*)::text FROM broker_provider_logins WHERE model_group_pending='[]'`, "2")
}

func (f *fixture) joinGroups(t *testing.T) {
	t.Helper()
	if err := workflow.JoinBrokerModelGroups(t.Context(), f.d.Owner); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) saveGroup(t *testing.T, g workflow.ModelGroup, members ...workflow.ModelMember) workflow.ModelGroup {
	t.Helper()
	g.Members = members
	saved, err := workflow.NewEngine(f.d.Owner, time.Now).SaveModelGroup(t.Context(), f.acct, g.ID, g)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestGroupLoginDisabledBeforeUsage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.groupHost(t)
	f.groupReading(t, claudeA)
	f.groupReading(t, claudeB, "7d")
	template := workflow.ModelMember{Provider: Claude, Model: "alpha", Login: claudeB, LongWindow: "7d", Enabled: true}
	off := template
	off.Login, off.Enabled = claudeA, false
	other := template
	other.Model = "beta"
	g := f.saveGroup(t, workflow.ModelGroup{Name: "Sample"}, template, off, other)
	if g.Members[1].LongWindow != "" {
		t.Fatal("unmetered member should have no window")
	}
	f.groupReading(t, claudeA, "7d")
	f.joinGroups(t)
	f.checkGroups(t, `SELECT string_agg(model||':'||enabled||':'||long_window,',' ORDER BY position)
		FROM model_group_members WHERE login='first@example.com'`, "alpha:false:,beta:true:7d")
}

func TestGroupLoginOwnerRemovalBeforeFirstTick(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.groupHost(t)
	f.groupReading(t, claudeA, "7d")
	f.groupReading(t, claudeB, "7d")
	template := workflow.ModelMember{Provider: Claude, Model: "alpha", Login: claudeB, LongWindow: "7d", Enabled: true}
	member := template
	member.Login = claudeA
	other := template
	other.Model = "beta"
	g := f.saveGroup(t, workflow.ModelGroup{Name: "Sample"}, template, member, other)
	f.saveGroup(t, g, template, other)
	f.joinGroups(t)
	f.checkGroups(t, "SELECT count(*)::text FROM model_group_members WHERE login='first@example.com'", "0")
	var id string
	if err := f.reader.QueryRow(t.Context(), "SELECT id::text FROM broker_provider_logins WHERE provider='claude'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := f.broker.Remove(t.Context(), f.acct, id); err != nil {
		t.Fatal(err)
	}
	f.enroll(t, Claude, claudeA, claudeFile("claude-a-refresh-0", f.start.Add(8*time.Hour), f.start.Add(29*24*time.Hour)))
	f.joinGroups(t)
	f.checkGroups(t, "SELECT count(*)::text FROM model_group_members WHERE login='first@example.com'", "2")
}

func TestGroupLoginOwnerRemovalWithPendingPool(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.groupHost(t)
	f.groupReading(t, claudeA, "7d")
	f.groupReading(t, claudeB, "7d", "extra/7d")
	template := workflow.ModelMember{Provider: Claude, Model: "alpha", Login: claudeB, LongWindow: "7d", Enabled: true}
	extra := template
	extra.LongWindow = "extra/7d"
	g := f.saveGroup(t, workflow.ModelGroup{Name: "Edited"}, template, extra)
	f.saveGroup(t, workflow.ModelGroup{Name: "Untouched"}, template, extra)
	f.joinGroups(t)
	f.checkGroups(t, "SELECT count(*)::text FROM model_group_members WHERE login='first@example.com'", "2")
	g.Revision++ // First pool joined.
	f.saveGroup(t, g, template, extra)
	f.groupReading(t, claudeA, "extra/7d")
	f.joinGroups(t)
	f.checkGroups(t, `SELECT string_agg(g.name||':'||m.long_window,',' ORDER BY g.name,m.position)
		FROM model_group_members m JOIN model_groups g ON g.id=m.group_id WHERE login='first@example.com'`,
		"Untouched:7d,Untouched:extra/7d")
}

func TestGroupLoginOwnerChangesWindowBeforeFirstTick(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.groupHost(t)
	f.groupReading(t, claudeA, "7d", "extra/7d")
	f.groupReading(t, claudeB, "7d")
	template := workflow.ModelMember{Provider: Claude, Model: "alpha", Login: claudeB, LongWindow: "7d", Enabled: true}
	member := template
	member.Login = claudeA
	other := template
	other.Model = "beta"
	g := f.saveGroup(t, workflow.ModelGroup{Name: "Sample"}, template, member, other)
	member.LongWindow = "extra/7d"
	f.saveGroup(t, g, template, member, other)
	f.joinGroups(t)
	f.checkGroups(t, `SELECT string_agg(model||':'||long_window,',' ORDER BY position)
		FROM model_group_members WHERE login='first@example.com'`, "alpha:extra/7d,beta:7d")
}

func TestGroupLoginFirstUsageAndOwnerChoices(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dbtest.Reader(t, f.d, "other-host")
	f.groupSQL(t, `INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES
		('claude','first@example.com',now(),now()), ('claude','another@example.com',now(),now()), ('codex','first@example.com',now(),now());
		INSERT INTO model_groups(account_id,name,token,deleted_at)
		SELECT account_id,n,n||'_model',CASE WHEN n='gone' THEN now() END FROM host_keys CROSS JOIN
			(VALUES ('mix'),('small'),('off'),('gone')) v(n);
		INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window,enabled)
		SELECT account_id,id,0,'claude','alpha','low','first@example.com','7d',name<>'off' FROM model_groups;
		INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window,enabled)
		SELECT account_id,id,v.* FROM model_groups CROSS JOIN (VALUES
			(1,'claude','alpha','high','first@example.com','7d',true),
			(2,'claude','alpha','low','another@example.com','7d',true),
			(3,'claude','alpha','low','first@example.com','extra/7d',true),
			(4,'claude','beta','','first@example.com','7d',false),
			(5,'codex','beta','','first@example.com','7d',true)
		) v WHERE name='mix'`)
	file := claudeFile("claude-a-refresh-0", f.start.Add(8*time.Hour), f.start.Add(29*24*time.Hour))
	l := f.enroll(t, Claude, claudeB, file)
	f.joinGroups(t)
	const added = `SELECT count(*)::text FROM model_group_members WHERE login='second@example.com'`
	f.checkGroups(t, added, "0")
	f.groupReading(t, claudeB, "7d")
	f.joinGroups(t)
	f.checkGroups(t, added, "3")
	const order = `SELECT string_agg(m.position||':'||m.thinking||':'||m.long_window,',' ORDER BY m.position)
		FROM model_group_members m JOIN model_groups g ON g.id=m.group_id WHERE name='mix' AND login='second@example.com'`
	f.checkGroups(t, order, "2:high:7d,4:low:7d")
	f.checkGroups(t, `SELECT count(*)::text FROM model_groups WHERE revision=2 AND account_id=(SELECT account_id FROM host_keys WHERE host='devbox-1')`, "2")
	f.checkGroups(t, `SELECT count(*)::text FROM audit_events WHERE actor_kind='server' AND object_type='model_group' AND summary->>'reason' LIKE '%enrolled%'`, "2")
	f.groupSQL(t, `DELETE FROM model_group_members WHERE login='second@example.com' AND thinking='high';
		UPDATE model_group_members SET enabled=false WHERE login='second@example.com'`)
	f.groupReading(t, claudeB, "extra/7d")
	f.joinGroups(t)
	f.checkGroups(t, order, "4:low:7d,6:low:extra/7d")
	if _, err := f.broker.RefreshNow(t.Context(), f.acct, l.ID); err != nil {
		t.Fatal(err)
	}
	if again := f.enroll(t, Claude, claudeB, file); again.ID != l.ID {
		t.Fatal("login identity changed")
	}
	f.groupReading(t, claudeB, "7d", "extra/7d")
	f.joinGroups(t)
	f.checkGroups(t, added, "3")
	f.checkGroups(t, `SELECT count(*)::text FROM model_group_members WHERE login='second@example.com' AND enabled`, "1")
	f.checkGroups(t, `SELECT count(*)::text FROM audit_events WHERE object_type='model_group'`, "3")
	if err := f.broker.Remove(t.Context(), f.acct, l.ID); err != nil {
		t.Fatal(err)
	}
	f.checkGroups(t, added, "0")
	f.checkGroups(t, `SELECT count(*)::text FROM model_group_members`, "18")
	if fresh := f.enroll(t, Claude, claudeB, file); fresh.ID == l.ID {
		t.Fatal("new enrollment reused a removed row")
	}
	f.joinGroups(t)
	f.checkGroups(t, added, "4")
}

func TestGroupLoginKeepsFullGroupEditable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.groupSQL(t, `INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude','another@example.com',now(),now());
		INSERT INTO model_groups(account_id,name,token) SELECT account_id,'Full','full_model' FROM host_keys;
		INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
		SELECT account_id,id,n,'claude','alpha','','another@example.com','7d' FROM model_groups CROSS JOIN generate_series(0,99) n`)
	f.groupReading(t, claudeA, "7d")
	f.joinGroups(t)
	f.checkGroups(t, "SELECT count(*)::text FROM model_group_members", "100")
	f.checkGroups(t, "SELECT revision::text FROM model_groups", "1")
}
