package grimm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// DevboxProposer quotes and proposes a burst devbox by hand (devbox.Detector). The proposal is
// pending until the human approves or denies it in the browser.
type DevboxProposer interface {
	Propose(ctx context.Context, accountID int64, by, sessionID string) (devbox.Proposal, error)
}

type devboxRepoProposer interface {
	ProposeWithOpts(ctx context.Context, accountID int64, by, sessionID string, opts devbox.ProposeOpts) (devbox.Proposal, error)
}

// devboxCall runs `ctl devbox`: the manager may propose a burst devbox for its session; approving
// and denying one is the human's alone, in the browser.
func (s *Service) devboxCall(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	action := ""
	if len(c.Args) > 0 {
		action = c.Args[0]
	}
	switch action {
	case "propose":
	case "approve", "deny":
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			_, err := whoIs(ctx, tx, account, host, agent)
			return err
		}); err != nil {
			return "", err
		}
		return "", refuse(403, "Grimm cannot %s a burst devbox; only the human can, on the devbox card in the browser", action)
	default:
		return "", badRequest("devbox propose")
	}
	var sess Session
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		sess, err = managerSession(ctx, tx, account, host, agent, "propose a burst devbox")
		return err
	}); err != nil {
		return "", err
	}
	if s.Devbox == nil {
		return "", refuse(503, "devbox autoscaling is not configured on this server")
	}
	var specs []devbox.RepoSpec
	rawRepos := c.Repos
	if len(rawRepos) == 0 && strings.TrimSpace(c.Repo) != "" {
		rawRepos = []string{c.Repo}
	}
	for _, raw := range rawRepos {
		sp, err := devbox.ParseRepoSpecString(raw)
		if err != nil {
			return "", badRequest("%v", err)
		}
		specs = append(specs, sp)
	}
	var p devbox.Proposal
	var err error
	if rp, ok := s.Devbox.(devboxRepoProposer); ok && len(specs) > 0 {
		p, err = rp.ProposeWithOpts(ctx, sess.Account, "grimm", sess.ID, devbox.ProposeOpts{Repos: specs})
	} else {
		p, err = s.Devbox.Propose(ctx, sess.Account, "grimm", sess.ID)
	}
	if err != nil {
		return "", devboxError(err)
	}
	return devboxProposedText(p), nil
}

// devboxError turns the detector's refusals into answers the manager can act on.
func devboxError(err error) error {
	switch {
	case errors.Is(err, devbox.ErrProposalPending):
		return conflict("%v: the human approves or denies it on its card in the browser", err)
	case errors.Is(err, devbox.ErrMaxActiveBoxes),
		errors.Is(err, devbox.ErrMonthlyBudgetExceeded),
		errors.Is(err, devbox.ErrBoxSpendCapExceeded):
		return conflict("%v", err)
	}
	return err
}

func devboxProposedText(p devbox.Proposal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "proposed burst devbox %s: pending the human's Approve/Deny on its card in this chat\n", p.ID)
	cpus, ram := p.Spec.CPUs, p.Spec.RAMGiB
	fmt.Fprintf(&b, "  %s · %d CPUs · %d GB RAM", p.Provider, cpus, ram)
	if p.Spec.Location != "" {
		fmt.Fprintf(&b, " · %s", p.Spec.Location)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "  $%.2f/h · est $%.2f total (%.1f h)\n", p.HourlyUSD, p.EstTotalUSD, p.EstHours)
	fmt.Fprintf(&b, "  caps: idle %d min · lifetime %d min · spend $%.2f\n", p.IdleTimeoutMin, p.HardLifetimeMin, p.SpendCapUSD)
	fmt.Fprintf(&b, "  quote expires %s", p.ExpiresAt.UTC().Format(time.RFC3339))
	if p.TriggerReason != "" {
		fmt.Fprintf(&b, "\n  reason: %s", p.TriggerReason)
	}
	if len(p.Repos) > 0 {
		var rs []string
		for _, r := range p.Repos {
			if r.Directory != "" {
				rs = append(rs, r.Repo+" ("+r.Directory+")")
			} else {
				rs = append(rs, r.Repo)
			}
		}
		fmt.Fprintf(&b, "\n  repos: %s", strings.Join(rs, ", "))
	}
	return b.String()
}
