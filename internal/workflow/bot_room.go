package workflow

import (
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"
)

// BotRoom is a host as a bot's turn would find it.
type BotRoom struct {
	Host string
	// Short is why it is short of room now, in words, by the limits that queue a run; "" when it is not.
	Short string
	// OnlyCPU says that it is short of processors alone. Work that starts there would add to that, but an
	// agent that is loaded already mostly waits for its model.
	OnlyCPU bool
	// Holds says that it can hold on to an agent that it has loaded: as it is now, it keeps to its limits on memory,
	// and no program there waits for any.
	Holds bool
	// Left is the share of it left with the turn on it, in whole percents: the tighter of memory and
	// processors (roomLeft). Measured is false for a host whose measurements do not say.
	Left     float64
	Measured bool
}

// BotRoomsTx are hosts, best first for a bot's turn: those that are not short of room before those that are, then
// the measured ones, then the one with the most room left, by the numbers a run's host is chosen by (mostRoom).
// Hosts that are as good as each other stay in the order given.
//
// A turn counts as a run's orchestrator does, an agent that starts, and so does each other bot's turn too
// new for the host's newest minute to show. A turn is no run: the most runs a host takes at once does not hold it, nor
// do the peaks that its runs may yet come to. But whether a host is short is said by the check that decides for its runs
// (decidedBy): with the dynamic check on, a host whose runs someone capped by hand is judged by the static one for turns too.
// It takes no queue lock and holds no room, so that the start of a turn never waits for the queue.
func (e *Engine) BotRoomsTx(ctx context.Context, tx pgx.Tx, hosts []string) ([]BotRoom, error) {
	ctx = withCPUReads(ctx)
	turn := candidate{Memory: finderMemory}
	out := make([]BotRoom, 0, len(hosts))
	for _, host := range hosts {
		c, err := e.loadCapacity(ctx, tx, host, "")
		if err != nil {
			return nil, err
		}
		if c.away == "" && c.hold == "" && !c.open {
			rows, err := tx.Query(ctx, `SELECT id::text FROM bot_turns WHERE host = $1 AND status IN ('starting', 'running') AND started_at >= $2`, host, c.m.At)
			if err != nil {
				return nil, err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				c.runs = append(c.runs, hostRun{ID: "turn " + id, Active: true, Starting: true, Reserving: true, Estimate: finderMemory})
			}
		}
		r := BotRoom{Host: host}
		mem, cpu, ok := c.roomLeft(turn)
		r.Left, r.Measured = math.Round(min(mem, cpu)), ok
		c.limits.DynamicAdmission = c.decidedBy() == decidedDynamic // said before the cap goes, which would change it
		c.limits.MaxConcurrentRuns, c.limits.MemPeakPct = 0, 0
		if r.Short, _ = c.fitsLimits(turn, false); r.Short == "" && c.short {
			r.Short = host + " is short of memory: programs have been waiting for it, or swap has grown fast"
		}
		r.OnlyCPU = r.Short != "" && !c.short && c.fitsButForCPU(turn)
		r.Holds = ok && c.holds()
		out = append(out, r)
	}
	last := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b BotRoom) int {
		return cmp.Or(cmp.Compare(last(a.Short != ""), last(b.Short != "")), cmp.Compare(last(!a.Measured), last(!b.Measured)), cmp.Compare(b.Left, a.Left))
	})
	return out, nil
}

// roomMinutes is how many of a host's last minutes holds looks at.
const roomMinutes = 3

// holds says whether the host keeps to its limits on memory as it is now. An agent that is loaded there is in what the host
// uses already, so going on with it adds nothing, and what else starts there does not depend on it. Elsewhere it would be
// loaded anew, and this one stays loaded until that is done. A minute says the least memory that was free in it, so one alone
// may be a program that came and went: the host must have been over its limits in each of the last roomMinutes.
func (c *capacity) holds() bool {
	d := *c
	d.runs = nil
	d.m.MemMin = max(d.m.MemMin, d.roomLately)
	return !c.short && d.fitsButForCPU(candidate{})
}

// fitsButForCPU says whether k would fit the host's limits if none of them were on its processors.
func (c *capacity) fitsButForCPU(k candidate) bool {
	d := *c
	d.limits.CPUPct, d.limits.LoadPerCPU, d.limits.ReservedCPUs = 0, 0, 0
	d.signals = slices.DeleteFunc(slices.Clone(c.signals), func(r reading) bool { return !r.memory })
	short, _ := d.fitsLimits(k, false)
	return short == ""
}
