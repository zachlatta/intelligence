package fleet

import (
	"context"

	"github.com/jackc/pgx/v5"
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
