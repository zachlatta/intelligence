package box

import (
	"testing"
	"time"
)

func TestIdleDecision(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		age              time.Duration
		attached, active bool
		want             string
	}{
		{22 * time.Hour, false, false, ""}, {23 * time.Hour, false, false, "warn"},
		{24 * time.Hour, true, false, ""}, {25 * time.Hour, false, true, ""}, {24 * time.Hour, false, false, "stop"},
	} {
		if got := idleDecision(c.age, c.attached, c.active); got != c.want {
			t.Errorf("%+v got %s", c, got)
		}
	}
}
