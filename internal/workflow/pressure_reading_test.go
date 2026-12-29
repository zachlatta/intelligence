package workflow

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The queue stops and goes on by the most of a minute's 10-second averages (psi_cpu_some), whatever the
// average over the whole minute (psi_cpu_some_avg) says.
func TestTheQueueReadsTheMostCPUPressureNotTheAverage(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, cpu_max_pct, mem_total, mem_available_min, psi_cpu_some, psi_cpu_some_avg)
		VALUES ('host-1', $1, 12, 8, 60, 90, 100, 60, 30, 5), ('host-1', $2, 12, 8, 60, 90, 100, 60, NULL, 50)`, now.Add(-time.Minute), now); err != nil {
		t.Fatal(err)
	}
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	ms, err := loadRecentMinutes(t.Context(), tx, "host-1", now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].CPUPressure == nil || *ms[0].CPUPressure != 30 || ms[1].CPUPressure != nil {
		t.Fatalf("minutes = %+v", ms)
	}
	c := &capacity{limits: DefaultLimits()}
	c.judge(ms[:1])
	if len(c.signals) == 0 || !c.signals[0].closed {
		t.Errorf("30%% at its most does not stop starts: %+v", c.signals)
	}
}
