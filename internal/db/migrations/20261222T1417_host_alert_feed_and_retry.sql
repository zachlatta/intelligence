-- Host alerts that reach the phone without PDW (internal/hostwatch).
--
-- Silent-host and daemon alerts went only to PDW and Web Push, so an outage that took PDW down with
-- a host told nobody. Each alert and each recovery is now also one notification_events row, which
-- the phone app streams, written in the transaction that opens or closes the alert. PDW is retried
-- with a growing delay instead of ten times, and hosts with no active runs alert too. Every column
-- has a default or is nullable, so a server from before this migration still works on this table.
ALTER TABLE host_silence_alerts
    ADD COLUMN alert_event_id bigint,
    ADD COLUMN recovery_event_id bigint,
    ADD COLUMN next_attempt_at timestamptz,
    ADD COLUMN pinned_bots text NOT NULL DEFAULT '';

COMMENT ON COLUMN host_silence_alerts.alert_event_id IS
    'notification_events.id of the alert in the account''s feed; NULL when there is none (an alert from before the feed had them, or a host with no account)';
COMMENT ON COLUMN host_silence_alerts.recovery_event_id IS
    'notification_events.id of the recovery in the account''s feed; NULL when there is none';
COMMENT ON COLUMN host_silence_alerts.next_attempt_at IS
    'When PDW is tried next while a send is due; NULL: at the next check';
COMMENT ON COLUMN host_silence_alerts.pinned_bots IS
    'Names of the bots pinned to the host (bots.host) when the alert opened, separated by "; "';
COMMENT ON COLUMN host_silence_alerts.alert_sent_at IS
    'When PDW accepted the alert; NULL with recovery_sent_at set: the host recovered first, and one message covered both';

COMMENT ON COLUMN notification_events.kind IS
    'Notification category: workflow_ask, workflow_failed, gateway_budget, bot_alert, bot_reply, bot_routine_paused, host_alert, host_recovered (test: retired test events)';
