package workflow

import (
	"context"
	"log"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/repolimit"
)

// Open runs per repository (README, The run queue): a new run that an agent launched waits while its
// repository has as many open runs as it lands in a day. Everything else goes as before, so what is
// closest to landing still goes first. With Limits.RepositoryLimit off, the default, nobody waits and
// repository_limit_holds records who would have.

type agentLaunchKey struct{}

// agentLaunch is a run an agent launches with its token, and the run's brief, which may say what it carries.
type agentLaunch struct{ token, input string }

// withAgentLaunch marks ctx as launching a run with an agent's token, which linkOriginTx puts on the run.
func withAgentLaunch(ctx context.Context, token, input string) context.Context {
	return context.WithValue(ctx, agentLaunchKey{}, agentLaunch{token, input})
}

func agentLaunchFrom(ctx context.Context) agentLaunch {
	l, _ := ctx.Value(agentLaunchKey{}).(agentLaunch)
	return l
}

// repositoryHold is why run candidateID ("" for one of workflowID's not made yet), about to begin on
// host in repo, waits for its repository, or "". Only the switch makes it wait.
func (e *Engine) repositoryHold(ctx context.Context, tx pgx.Tx, candidateID, workflowID, host, repo string) (string, error) {
	launch := agentLaunchFrom(ctx)
	if !e.Limits.RepositoryLimit || candidateID == "" && launch.token == "" {
		return "", nil
	}
	var h *repolimit.Hold
	var err error
	if candidateID != "" {
		h, err = repolimit.At(ctx, tx, candidateID, host, repo, e.Now())
	} else {
		h, err = repolimit.AtLaunch(ctx, tx, workflowID, taskName(launch.input), initialSummaryFrom(ctx), launch.input, host, repo, e.Now())
	}
	if err != nil || h == nil {
		return "", err
	}
	return h.Reason(), nil
}

// withoutHeld is host's queue without the runs that wait for their repository: they take no turn and
// hold no one behind them. held says why each of those waits, by id.
func (e *Engine) withoutHeld(ctx context.Context, tx pgx.Tx, queue []run, created []time.Time, ranks []queueRank) (_ []run, _ []time.Time, _ []queueRank, held map[string]repolimit.Hold, err error) {
	if !e.Limits.RepositoryLimit || len(queue) == 0 {
		return queue, created, ranks, nil, nil
	}
	if held, err = repolimit.Held(ctx, tx, e.Now()); err != nil || len(held) == 0 {
		return queue, created, ranks, nil, err
	}
	q, c, rk := make([]run, 0, len(queue)), make([]time.Time, 0, len(queue)), make([]queueRank, 0, len(queue))
	for i, r := range queue {
		if _, ok := held[r.ID]; !ok {
			q, c, rk = append(q, r), append(c, created[i]), append(rk, ranks[i])
		}
	}
	return q, c, rk, held, nil
}

// recordRepositoryHold notes, with the switch off, that r would have waited for its repository rather
// than begin now. A record that fails is logged: it never stops a run.
func (e *Engine) recordRepositoryHold(ctx context.Context, tx pgx.Tx, r run) {
	if e.Limits.RepositoryLimit || r.Repo == "" {
		return
	}
	if err := repolimit.Record(ctx, tx, r.ID, r.Host, r.Repo, e.Now()); err != nil && ctx.Err() == nil {
		log.Printf("repository limit: recording run %s: %v", r.ID, err)
	}
}
