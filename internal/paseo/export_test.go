package paseo

import "time"

// SetUpdateLimitsForTest sets how long a reader may leave an update untaken and how many agents
// and workspaces may wait for it, for clients dialed until the returned func restores them. Only
// tests that do not run in parallel may call it.
func SetUpdateLimitsForTest(stall time.Duration, waiting int) (restore func()) {
	oldStall, oldWaiting := updateStall, maxWaitingUpdates
	updateStall, maxWaitingUpdates = stall, waiting
	return func() { updateStall, maxWaitingUpdates = oldStall, oldWaiting }
}
