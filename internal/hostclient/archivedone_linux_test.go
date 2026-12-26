package hostclient

import (
	"os"
	"strings"
	"testing"
)

// Not every provider tells Paseo of a command it left running, so the host looks for one itself.
func TestASessionWithACommandStillRunningIsNotArchived(t *testing.T) {
	t.Parallel()
	before := survivors(agentProcs(t, "one-with-command", "antigravity"))
	d, w := doneDaemon(t, runAgent("one-with-command", "w1", "idle"))
	d.SetTimeline("one-with-command", "e1")
	w.mu.Lock()
	w.status.PID = os.Getpid() // this test plays the daemon the runtimes are under
	w.mu.Unlock()
	if got, why := archiveDoneNow(t, d, w, `{"agentId":"one-with-command","doneAt":{"epoch":"e1","seq":0}}`); len(got) != 0 || !strings.Contains(why, "command") {
		t.Errorf("archived %v (%q), with %v running", got, why, before)
	}
}
