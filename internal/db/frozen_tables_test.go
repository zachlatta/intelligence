package db_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// frozenTables are the tables that settings, audit, notices, images, the columns of hosts, containers, credentials and
// run_secrets took the place of. They are there, as a copy to look back at, until a later release drops them. Those from images
// on are called old_<name>, and nothing may use the name that they had either.
var frozenTables = []string{
	// settings
	"bot_comms_settings", "devbox_allowed_work", "devbox_quote_defaults", "devbox_spend_limit_server", "devbox_spend_limits",
	"ephemeral_host_device_ids", "owner_time_zones", "provider_plan_settings",
	// audit
	"audit_events", "agent_approval_token_uses", "agent_token_inline_attempts", "signoff_inline_attempts", "devbox_spend_limit_changes",
	"secret_events", "secret_policy_events", "workflow_proposal_events", "workflow_run_secret_fetches",
	// notices
	"notification_events", "bot_alert_deliveries", "devbox_budget_alerts", "ended_run_digests", "gateway_health_alerts", "host_silence_alerts",
	"model_quota_alerts", "signoff_digests", "whats_new", "whats_new_seen", "workflow_run_dependency_alerts", "workflow_run_failure_alerts",
	// images
	"old_devbox_images", "old_runtime_images",
	// hosts
	"old_host_admission_overrides", "old_host_filesystems", "old_host_gpus", "old_host_probes", "old_host_provider_refusals",
	// containers
	"old_run_containers", "old_run_container_cleanups", "old_run_environment_tries", "old_saved_setup_builds", "old_saved_setup_build_minutes",
	// credentials and run_secrets
	"old_sessions", "old_mcp_tokens", "old_sql_read_tokens", "old_workflow_api_keys", "old_bot_alert_keys", "old_host_enrollments", "old_host_pdw_tokens",
	"old_workflow_run_secrets",
}

// Nothing in the database reads, writes or points at a frozen table, and no comment sends anyone to one. Left out: what is a
// frozen table's own (a key between two of them, the triggers of two trails), and a name that is only a text, as a source in audit_log.
func TestNothingUsesAFrozenTable(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var n int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = ANY($1)`, frozenTables).Scan(&n); err != nil || n != len(frozenTables) {
		t.Fatalf("%d of the %d frozen tables are there (%v)", n, len(frozenTables), err)
	}
	names := slices.Clone(frozenTables)
	for _, name := range frozenTables {
		if was, ok := strings.CutPrefix(name, "old_"); ok && was != "sessions" { // a word that comments use for other things
			names = append(names, was)
		}
	}
	var used string
	if err := d.Owner.QueryRow(ctx, `WITH frozen AS (SELECT oid FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relname = ANY($2))
		SELECT coalesce(string_agg(name, ', ' ORDER BY name), '') FROM (
			SELECT 'view ' || viewname AS name FROM pg_views WHERE schemaname = 'public' AND regexp_replace(definition, '''[^'']*''', '', 'g') ~ $1
			UNION ALL SELECT 'function ' || proname FROM pg_proc p WHERE pronamespace = 'public'::regnamespace AND pg_get_functiondef(p.oid) ~ $1
				AND NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgfoid = p.oid AND tgrelid IN (SELECT oid FROM frozen))
			UNION ALL SELECT 'trigger ' || tgname || ' on ' || tgrelid::regclass FROM pg_trigger WHERE NOT tgisinternal
				AND tgrelid IN (SELECT oid FROM frozen) AND tgrelid::regclass::text NOT IN ('audit_events', 'secret_events')
			UNION ALL SELECT 'foreign key ' || conname FROM pg_constraint WHERE contype = 'f'
				AND confrelid IN (SELECT oid FROM frozen) AND conrelid NOT IN (SELECT oid FROM frozen)
			UNION ALL SELECT 'policy ' || policyname || ' on ' || tablename FROM pg_policies WHERE concat(qual, with_check) ~ $1 AND NOT tablename = ANY($2)
			UNION ALL SELECT 'comment on ' || coalesce(objoid::regclass::text, '') || ': ' || description FROM pg_description
				WHERE classoid = 'pg_class'::regclass AND description ~ $1 AND objoid NOT IN (SELECT oid FROM frozen)
		) used`, `\m(`+strings.Join(names, "|")+`)\M`, frozenTables).Scan(&used); err != nil || used != "" {
		t.Errorf("still used by %s (%v)", used, err)
	}
}
