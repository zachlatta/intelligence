package workflow

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"
)

// asking is a run that needs a host: what it needs there, and how it asks for room.
type asking struct {
	needs      []modelNeed
	account    int64
	id         string // "" for a run not made yet
	workflowID string
	ref        repoRef // its project ("" when its finder is still to choose one)
	selected   bool
	priority   string
	tier       int
}

// asks is r asking for room at priority.
func (r run) asks(ref repoRef, selected bool, priority string, tier int) asking {
	return asking{needs: runModelNeeds(r), account: r.Account, id: r.ID, workflowID: r.WorkflowID, ref: ref, selected: selected, priority: priority, tier: tier}
}

// admitted is a host that can start a run now, and the run as that host's admission check counts it.
type admitted struct {
	host string
	k    candidate
}

// admitting are those of hosts, in order, that can run a's models (catalogReason) and whose own
// admission check (room, or for an immediate run only its hard guardrails) admits it in the host's own
// folder for its project; with one, only the first. Call it holding every host's queue lock.
func (e *Engine) admitting(ctx context.Context, tx pgx.Tx, hosts []string, a asking, one bool) ([]admitted, error) {
	var places repoPlaces
	var out []admitted
	for _, h := range hosts {
		if why, err := catalogReason(ctx, tx, h, a.needs); err != nil || why != "" {
			if err != nil {
				return nil, err
			}
			continue
		}
		repo := a.ref.dir
		if repo != "" && h != a.ref.host {
			if places == nil {
				var err error
				if places, err = loadRepoPlaces(ctx, tx, a.account); err != nil {
					return nil, err
				}
			}
			repo, _ = places.on(h, a.ref)
		}
		est, err := repositoryMemory(ctx, tx, a.account, h, a.workflowID, repo, a.selected)
		if err != nil {
			return nil, err
		}
		var why string
		if a.priority == PriorityImmediate {
			why, _, err = e.roomImmediate(ctx, tx, h, a.id, a.workflowID, repo, est)
		} else {
			why, _, _, err = e.roomDecision(ctx, tx, h, a.id, a.workflowID, repo, est, a.tier)
		}
		if err != nil {
			return nil, err
		}
		if why == "" {
			out = append(out, admitted{h, candidate{ID: a.id, Memory: est.Bytes, Workflow: a.workflowID}})
			if one {
				break
			}
		}
	}
	return out, nil
}

// firstWithRoom is the first of hosts that admits a, or "".
func (e *Engine) firstWithRoom(ctx context.Context, tx pgx.Tx, hosts []string, a asking) (string, error) {
	in, err := e.admitting(ctx, tx, hosts, a, true)
	if err != nil || len(in) == 0 {
		return "", err
	}
	return in[0].host, nil
}

// roomLeft is the share of the host's memory and of its processors left with k on it, past what the
// host reserves, from the numbers its admission check uses (project): the runs still starting count,
// and k and the peaks to come at their peak. ok is false for a host whose measurements do not say.
func (c *capacity) roomLeft(k candidate) (memPct, cpuPct float64, ok bool) {
	m := c.m
	if c.away != "" || c.hold != "" || c.open || m.MemTotal <= 0 || m.CPUs <= 0 {
		return 0, 0, false
	}
	p := c.project(k, false)
	ceiling := float64(max(m.MemCeiling, m.MemTotal))
	memPct = 100 * (ceiling - max(p.used, 0) - p.starts - p.peak() - float64(c.limits.ReservedMemoryBytes)) / ceiling
	busy := 100*m.Load1/float64(m.CPUs) + 100*p.load // a host that reports no CPU %
	if m.CPU != nil {
		busy = *m.CPU + p.cpu
	}
	return memPct, 100 - busy - 100*c.limits.ReservedCPUs/float64(m.CPUs), true
}

// mostRoom is the host for a run nobody named one for: of those of hosts that admit it now, the one
// with the most room left with the run on it, by the tighter of its memory and its processors in whole
// percents, or with DynamicAdmission by its score (dynamic.go). A tie goes to home, the workflow's own
// host, then by name; a host that sends no measurements comes after those that do, and a burst devbox
// after every permanent host. An immediate
// run goes to home whenever that admits it, as it may need a login kept there. why says why that host, in
// words; both are "" when none admits the run. Call it holding every host's queue lock.
func (e *Engine) mostRoom(ctx context.Context, tx pgx.Tx, hosts []string, home string, a asking) (host, why string, _ error) {
	ctx = withCPUReads(ctx)
	if a.priority == PriorityImmediate && slices.Contains(hosts, home) {
		h, err := e.firstWithRoom(ctx, tx, []string{home}, a)
		if err != nil || h != "" {
			return h, "immediate work stays on its workflow's own machine while that can start it", err
		}
		hosts = slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return h == home })
	}
	in, err := e.admitting(ctx, tx, hosts, a, false)
	switch {
	case err != nil || len(in) == 0:
		return "", "", err
	case len(in) == 1:
		return in[0].host, in[0].host + " is the only machine that can take it and has room now", nil
	}
	type choice struct {
		host     string
		mem, cpu float64
		measured bool
		box      bool
		score    int
	}
	choices := make([]choice, len(in))
	scored := e.Limits.DynamicAdmission // by the dynamic check's score, when it can judge every one of them
	for i, h := range in {
		c, err := e.loadCapacity(ctx, tx, h.host, a.workflowID)
		if err != nil {
			return "", "", err
		}
		ch := choice{host: h.host}
		ch.mem, ch.cpu, ch.measured = c.roomLeft(h.k)
		ch.mem, ch.cpu = math.Round(ch.mem), math.Round(ch.cpu)
		if c.basis() == basisNone {
			scored = false
		} else {
			ch.score = c.score(h.k)
		}
		if ch.box, err = IsDevbox(ctx, tx, h.host); err != nil {
			return "", "", err
		}
		choices[i] = ch
	}
	last := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	room := func(a, b choice) int { // less is better
		if scored {
			return cmp.Or(cmp.Compare(last(a.box), last(b.box)), cmp.Compare(b.score, a.score))
		}
		return cmp.Or(cmp.Compare(last(a.box), last(b.box)), cmp.Compare(last(!a.measured), last(!b.measured)),
			cmp.Compare(min(b.mem, b.cpu), min(a.mem, a.cpu)))
	}
	slices.SortFunc(choices, func(a, b choice) int {
		return cmp.Or(room(a, b), cmp.Compare(last(a.host != home), last(b.host != home)), cmp.Compare(a.host, b.host))
	})
	best := choices[0]
	tie := ""
	if room(best, choices[1]) == 0 {
		tie = ", first by name of those with as much"
		if best.host == home {
			tie = ", and is its workflow's own of those with as much"
		}
	}
	if !best.measured {
		return best.host, best.host + " can start it now" + tie, nil
	}
	if scored {
		return best.host, fmt.Sprintf("%s has the most room left of the %d machines that can start it now: a score of %d of 100 with this run on it%s",
			best.host, len(choices), best.score, tie), nil
	}
	return best.host, fmt.Sprintf("%s has the most room left of the %d machines that can start it now: %.0f%% of its memory and %.0f%% of its processor with this run on it%s",
		best.host, len(choices), best.mem, best.cpu, tie), nil
}

// waitsHere says, after why a run has to wait on host, why it waits there though nobody named it.
func waitsHere(host, home string) string {
	return "; nobody named a machine for it, so it waits on " + ownWords(host, home) + ", and goes to the one with the most room once any can start it"
}

// ownWords is host, and that it is the workflow's own when it is home.
func ownWords(host, home string) string {
	if host == home {
		host += ", its workflow's own"
	}
	return host
}
