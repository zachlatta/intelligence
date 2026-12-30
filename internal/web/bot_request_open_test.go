package web

import (
	"fmt"
	"testing"
)

func TestRequestRouteOpensAnOldRequest(t *testing.T) {
	t.Parallel()
	o := newOldRequests(t)
	id := o.old[0].ID
	open := fmt.Sprintf(`{"op":"open","id":%d,"carrier":"reader","why":"Not found yet"}`, id)
	o.exec(`UPDATE bot_turns SET status='queued',finished_at=NULL,settled_at=NULL WHERE id=$1`, o.old[0].TurnID)
	o.sends(open, 409, "guide is at work")
	o.exec(`UPDATE bot_turns SET status='canceled',finished_at=now(),settled_at=now() WHERE id=$1`, o.old[0].TurnID)
	o.settles(id, open)
}
