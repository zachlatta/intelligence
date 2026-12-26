package bot

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A host reloads a warm agent ahead of its next turn, and the agent is not idle meanwhile. A turn ends, and
// its answer is posted, only while its agent is idle: the host has to wait until the turn has ended here.
func TestAHostReloadsAnAgentOnlyAfterItsTurnHasEnded(t *testing.T) {
	t.Parallel()
	if longest := lateGrace + steerGrace; hostclient.EarlyReloadGrace <= longest {
		t.Fatalf("a host may reload an agent %s after its turn, which may still run for %s", hostclient.EarlyReloadGrace, longest)
	}
}
