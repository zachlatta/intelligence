package web

import (
	"fmt"
	"testing"
)

func TestRequestRouteDoneOfAnOldRequest(t *testing.T) {
	t.Parallel()
	o := newOldRequests(t)
	o.settles(o.old[1].ID, fmt.Sprintf(`{"op":"done","id":%d,"why":"It asked for nothing"}`, o.old[1].ID))
}
