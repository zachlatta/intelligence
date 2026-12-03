package grimm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// fakeProposer records Propose calls and answers with a fixed quote or error.
type fakeProposer struct {
	calls []fakeProposeCall
	err   error
}

type fakeProposeCall struct {
	account   int64
	by        string
	sessionID string
	repos     []devbox.RepoSpec
}

func (f *fakeProposer) Propose(ctx context.Context, accountID int64, by, sessionID string) (devbox.Proposal, error) {
	return f.ProposeWithOpts(ctx, accountID, by, sessionID, devbox.ProposeOpts{})
}

func (f *fakeProposer) ProposeWithOpts(_ context.Context, accountID int64, by, sessionID string, opts devbox.ProposeOpts) (devbox.Proposal, error) {
	f.calls = append(f.calls, fakeProposeCall{accountID, by, sessionID, opts.Repos})
	if f.err != nil {
		return devbox.Proposal{}, f.err
	}
	return devbox.Proposal{
		ID:              "6f1c2d3e-0000-4000-8000-000000000001",
		AccountID:       accountID,
		SessionID:       sessionID,
		Status:          "pending",
		Provider:        "hetzner-auction",
		Spec:            devbox.Spec{Provider: "hetzner-auction", CPUs: 16, RAMGiB: 64, HourlyUSD: 0.25},
		HourlyUSD:       0.25,
		EstHours:        4,
		EstTotalUSD:     1,
		IdleTimeoutMin:  30,
		HardLifetimeMin: 360,
		SpendCapUSD:     5,
		TriggerReason:   "Proposed by grimm",
		Repos:           opts.Repos,
		ExpiresAt:       time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC),
	}, nil
}

func TestParseCLIDevbox(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"ctl", "devbox", "propose"}, nil)
	if err != nil || c.Verb != "devbox" || len(c.Args) != 1 || c.Args[0] != "propose" {
		t.Fatalf("propose = %+v, %v", c, err)
	}
	// Proposing quotes a provider and posts a card: never the default of a bare `ctl devbox`.
	if _, err := ParseCLI([]string{"ctl", "devbox"}, nil); err == nil {
		t.Fatal("bare ctl devbox parsed, want an error naming propose")
	}
	for _, verb := range []string{"approve", "deny"} {
		c, err = ParseCLI([]string{"ctl", "devbox", verb, "abc"}, nil)
		if err != nil || c.Verb != "devbox" || c.Args[0] != verb {
			t.Fatalf("%s = %+v, %v (parsed so the server can refuse it)", verb, c, err)
		}
	}
	if _, err := ParseCLI([]string{"ctl", "devbox", "launch"}, nil); err == nil {
		t.Fatal("ctl devbox launch parsed, want an error")
	}
	if _, err := ParseCLI([]string{"ctl", "devbox", "propose", "extra"}, nil); err == nil {
		t.Fatal("ctl devbox propose extra parsed, want an error")
	}
	if !strings.Contains(CLIUsage, "ctl devbox propose") {
		t.Fatal("CLIUsage does not list ctl devbox propose")
	}
}

func TestManagerPromptTeachesDevboxPropose(t *testing.T) {
	t.Parallel()
	p := managerPrompt(Session{Repo: "/w/app", Branch: "grimm/1", Host: "host-1", MaxWorkers: 5}, nil, nil)
	if !strings.Contains(p, "devbox propose") || !strings.Contains(p, "only the human") {
		t.Fatal("the manager prompt does not teach ctl devbox propose and that only the human approves")
	}
}

// The manager proposes a burst devbox for its own session through the detector; workers cannot,
// and nobody from an agent can approve or deny one.
func TestDevboxProposeIsManagerOnlyAndHumanApproves(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	fake := &fakeProposer{}
	r.s.Devbox = fake
	id := r.readyAs("mgr")
	r.lead(id, "athena", "w-1", 0)

	out, err := r.as("mgr", Call{Verb: "devbox", Args: []string{"propose"}})
	if err != nil {
		t.Fatalf("propose: %q, %v", out, err)
	}
	if len(fake.calls) != 1 || fake.calls[0].account != r.acct || fake.calls[0].by != "grimm" || fake.calls[0].sessionID != id || len(fake.calls[0].repos) != 0 {
		t.Fatalf("Propose calls = %+v, want one for account %d by grimm in session %s", fake.calls, r.acct, id)
	}
	for _, want := range []string{"6f1c2d3e-0000-4000-8000-000000000001", "hetzner-auction", "16 CPUs", "64 GB", "$0.25/h", "$1.00", "$5.00", "2026-12-02T15:00:00Z", "Approve"} {
		if !strings.Contains(out, want) {
			t.Fatalf("propose output lacks %q:\n%s", want, out)
		}
	}

	_, err = r.as("w-1", Call{Verb: "devbox", Args: []string{"propose"}})
	wantStatus(t, err, 403, "only the Grimm manager")
	if len(fake.calls) != 1 {
		t.Fatalf("a worker's propose reached the detector: %+v", fake.calls)
	}

	for _, agent := range []string{"mgr", "w-1"} {
		for _, verb := range []string{"approve", "deny"} {
			_, err := r.as(agent, Call{Verb: "devbox", Args: []string{verb, "6f1c2d3e-0000-4000-8000-000000000001"}})
			wantStatus(t, err, 403, "only the human")
		}
	}
	if _, err := r.as("stranger", Call{Verb: "devbox", Args: []string{"propose"}}); err == nil {
		t.Fatal("an agent outside any session proposed a devbox")
	}
	_, err = r.as("mgr", Call{Verb: "devbox"})
	wantStatus(t, err, 400, "devbox propose")
	if len(fake.calls) != 1 {
		t.Fatalf("Propose calls = %d, want 1", len(fake.calls))
	}

	// The detector's refusals come back as conflicts, with its reason.
	fake.err = devbox.ErrProposalPending
	_, err = r.as("mgr", Call{Verb: "devbox", Args: []string{"propose"}})
	wantStatus(t, err, 409, "already pending")
	fake.err = devbox.ErrMaxActiveBoxes
	_, err = r.as("mgr", Call{Verb: "devbox", Args: []string{"propose"}})
	wantStatus(t, err, 409, "maximum active")
}

func TestDevboxProposeUnconfiguredIsUnavailable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.readyAs("mgr")
	_, err := r.as("mgr", Call{Verb: "devbox", Args: []string{"propose"}})
	wantStatus(t, err, 503, "not configured")
}

func TestDevboxProposeWithReposPassesNormalizedSpecs(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"ctl", "devbox", "propose", "--repo", "acme/app:/w/app", "--repo", "acme/tools"}, nil)
	if err != nil {
		t.Fatalf("ParseCLI: %v", err)
	}
	if len(c.Repos) != 2 || c.Repos[0] != "acme/app:/w/app" || c.Repos[1] != "acme/tools" {
		t.Fatalf("Repos = %+v", c.Repos)
	}

	r := newRig(t)
	fake := &fakeProposer{}
	r.s.Devbox = fake
	r.readyAs("mgr")

	out, err := r.as("mgr", c)
	if err != nil {
		t.Fatalf("propose with repos: %v", err)
	}
	if len(fake.calls) != 1 || len(fake.calls[0].repos) != 2 {
		t.Fatalf("calls = %+v", fake.calls)
	}
	if fake.calls[0].repos[0].Repo != "acme/app" || fake.calls[0].repos[0].Directory != "/w/app" || fake.calls[0].repos[1].Repo != "acme/tools" {
		t.Fatalf("normalized repos = %+v", fake.calls[0].repos)
	}
	if !strings.Contains(out, "acme/app (/w/app)") || !strings.Contains(out, "acme/tools") {
		t.Fatalf("output missing repos:\n%s", out)
	}
}
