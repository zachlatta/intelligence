package workflow

import (
	"errors"
	"testing"

	"github.com/zachlatta/intelligence/internal/audit"
)

// The human paths must refuse agent credentials before even looking up the
// proposal. Agent approvals need their own scope and recorded-filer checks.
func TestProposalOwnerDecisionRefusesAgentCallers(t *testing.T) {
	t.Parallel()
	e := new(Engine)
	for _, kind := range []string{audit.ActorAgentToken, audit.ActorBotTurn} {
		ctx := audit.WithActor(t.Context(), audit.Actor{Kind: kind})
		for name, err := range map[string]error{
			"single": e.DecideWithSecrets(ctx, 1, "owner", "", "approve", "", nil),
			"group":  e.DecideBotChanges(ctx, 1, "owner", "approve", "", nil, nil),
		} {
			var ref *Refusal
			if !errors.As(err, &ref) || !ref.Forbidden {
				t.Errorf("%s %s = %v, want caller refused", kind, name, err)
			}
		}
	}
}
