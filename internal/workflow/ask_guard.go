package workflow

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// The last read before what a bot asks for is recorded, in that same transaction (README, Bots: Check before asking).

type liveCheckKey struct{}

// WithLiveCheck has what ctx files or asks for as bot read what covers it once more, in the transaction that records
// it: of two that ask for the same at once, one does.
func WithLiveCheck(ctx context.Context, bot string) context.Context {
	return context.WithValue(ctx, liveCheckKey{}, bot)
}

func stillAsks(l LiveState, err error) error {
	if err == nil && l.Outcome != LiveAsk {
		return conflict("%s", "Nothing was asked: "+l.State)
	}
	return err
}

func filingStillAsks(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest, bots BotProposalHandler, now time.Time) error {
	bot, on := ctx.Value(liveCheckKey{}).(string)
	if !on {
		return nil
	}
	return stillAsks(ReadFiling(ctx, tx, account, bot, r, bots, now))
}

func accessStillAsks(ctx context.Context, tx pgx.Tx, account int64, bot string, req AgentTokenRequest, now time.Time) error {
	if _, on := ctx.Value(liveCheckKey{}).(string); !on {
		return nil
	}
	return stillAsks(ReadBotAccess(ctx, tx, account, bot, req, now))
}

type checkedAskKey struct{}

// WithCheckedAsk has an escalation refused when the run's ask is not at revision (ReadRunAsk) any more.
func WithCheckedAsk(ctx context.Context, revision string) context.Context {
	return context.WithValue(ctx, checkedAskKey{}, revision)
}

func askUnchanged(ctx context.Context, tx pgx.Tx, account int64, run string, now time.Time) error {
	revision, on := ctx.Value(checkedAskKey{}).(string)
	if !on {
		return nil
	}
	l, err := ReadRunAsk(ctx, tx, account, run, now)
	if err == nil && l.Revision != revision {
		return conflict("Nothing was asked: the run changed since it was checked. Now %s", l.State)
	}
	return err
}
