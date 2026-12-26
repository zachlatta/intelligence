package fleet

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/plans"
)

// DisabledProviderError is a terminal launch refusal, not a transient host failure.
type DisabledProviderError = plans.DisabledProviderError

// DisabledProviders reads deployment plan policy; installed CLIs do not imply paid subscriptions.
func DisabledProviders(ctx context.Context, q plans.Querier) ([]string, error) {
	return plans.DisabledProviders(ctx, q)
}

// ProviderRule overrides legacy model lists in saved instructions without rewriting history.
func ProviderRule(providers []string) string {
	return plans.ProviderRule(providers)
}

// CheckProvider refuses provider if it is one of disabled (from DisabledProviders).
func CheckProvider(disabled []string, provider string) error {
	return plans.CheckProvider(disabled, provider)
}

// checkCommandProvider refuses a command that would start or resume work on a disabled provider.
func checkCommandProvider(ctx context.Context, tx pgx.Tx, host, kind string, parsed any) error {
	disabled, err := DisabledProviders(ctx, tx)
	if err != nil || len(disabled) == 0 {
		return err
	}
	provider, scheduleID := "", ""
	switch a := parsed.(type) {
	case hostclient.ContinueEmailArgs:
		// Archived agents disappear from the live fleet. Their retained workflow
		// snapshot still identifies the provider that restoration would resume.
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT provider FROM recorded_agents WHERE host=$1 AND id=$2),'')`, host, a.AgentID).Scan(&provider); err != nil {
			return err
		}
	case hostclient.CreateAgentArgs:
		provider = a.Provider
	case hostclient.BotTurnStartArgs:
		provider = a.Provider
	case hostclient.CreateWorkspaceArgs:
		if a.Agent != nil {
			provider = a.Agent.Provider
		}
	case hostclient.ScheduleArgs:
		if a.Agent != nil {
			provider = a.Agent.Provider
		}
		if provider == "" && kind == hostclient.UpdateScheduleKind {
			scheduleID = a.ScheduleID
		}
	case hostclient.ScheduleIDArgs:
		if kind == hostclient.ResumeScheduleKind || kind == hostclient.RunScheduleKind {
			scheduleID = a.ScheduleID
		}
	}
	if scheduleID != "" {
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT provider FROM schedules WHERE host=$1 AND id=$2),'')`, host, scheduleID).Scan(&provider); err != nil {
			return err
		}
	}
	return CheckProvider(disabled, provider)
}

// launchProviderSQL is the provider a commands row would start or resume an agent with, as
// checkCommandProvider finds it when the command is queued; NULL for a command that starts none.
const launchProviderSQL = `(CASE
	WHEN commands.kind IN ('` + hostclient.CreateAgentKind + `', '` + hostclient.BotTurnStartKind + `', '` + hostclient.CreateWorkspaceKind + `', '` + hostclient.CreateScheduleKind + `', '` + hostclient.UpdateScheduleKind + `')
		AND coalesce(commands.args->>'provider', commands.args#>>'{agent,provider}', '') <> '' THEN coalesce(commands.args->>'provider', commands.args#>>'{agent,provider}')
	WHEN commands.kind = '` + hostclient.ContinueEmailKind + `' THEN (SELECT a.provider FROM recorded_agents a WHERE a.host = commands.host AND a.id = commands.args->>'agentId')
	WHEN commands.kind IN ('` + hostclient.UpdateScheduleKind + `', '` + hostclient.ResumeScheduleKind + `', '` + hostclient.RunScheduleKind + `')
		THEN (SELECT s.provider FROM schedules s WHERE s.host = commands.host AND s.id = commands.args->>'scheduleId') END)`

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// RefuseDisabled fails the commands of host ("" for every host) that no host has yet and that would start or
// resume an agent of a provider that is off now: it was on when they were queued.
func RefuseDisabled(ctx context.Context, tx execer, host string, at time.Time) error {
	_, err := tx.Exec(ctx, `WITH refused AS (UPDATE commands SET status = 'failed', finished_at = $2, error = 'provider ' || lower(`+launchProviderSQL+`) || ' is disabled'
		WHERE status = 'queued' AND ($1 = '' OR host = $1) AND EXISTS (SELECT 1 FROM provider_plan_settings WHERE NOT enabled)
			AND lower(`+launchProviderSQL+`) IN (SELECT provider FROM provider_plan_settings WHERE NOT enabled) RETURNING id)
		SELECT pg_notify('`+channel+`', 'command:' || id) FROM refused`, host, at)
	return err
}

// PauseDisabledSchedulesTx has hosts pause the active schedules they keep for provider, as RecordSchedules does
// for one they report later.
func PauseDisabledSchedulesTx(ctx context.Context, tx pgx.Tx, provider string, at time.Time) error {
	rows, err := tx.Query(ctx, `SELECT s.host, s.id FROM schedules s WHERE s.provider = $1 AND s.status = 'active' AND NOT EXISTS (SELECT 1 FROM commands c
		WHERE c.host = s.host AND c.kind = 'pause_schedule' AND c.args->>'scheduleId' = s.id AND c.status IN ('queued', 'sent', 'running'))`, provider)
	if err != nil {
		return err
	}
	type kept struct{ Host, ID string }
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[kept])
	if err != nil {
		return err
	}
	for _, s := range list {
		args, err := json.Marshal(hostclient.ScheduleIDArgs{ScheduleID: s.ID})
		if err != nil {
			return err
		}
		if _, err := EnqueueTx(ctx, tx, s.Host, hostclient.PauseScheduleKind, args, 24*time.Hour, at); err != nil {
			return err
		}
	}
	return nil
}
