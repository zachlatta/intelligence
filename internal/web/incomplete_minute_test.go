package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// unread are the ways a minute is not complete. An older host client sends 0 for what it could not
// read, a newer one leaves it out: the server reads both the same (internal/resources tests that).
var unread = map[string]struct {
	spoil func(*resources.Minute)
	says  string
}{
	"total memory":     {func(m *resources.Minute) { m.MemTotal, m.MemAvailableMin = 0, 0 }, "total memory, available memory"},
	"available memory": {func(m *resources.Minute) { m.MemAvailableMin = 0 }, "available memory"},
	"CPU count":        {func(m *resources.Minute) { m.CPUs = 0 }, "CPU count"},
	"CPU use":          {func(m *resources.Minute) { m.CPUAvgPct = nil }, "CPU use"},
	"everything": {func(m *resources.Minute) { *m = resources.Minute{Minute: m.Minute, Samples: 3} },
		"total memory, available memory, CPU count, CPU use"},
}

// sendMinute sends b's host's minute at at: cpu % busy with half its memory free, then spoil.
func sendMinute(t *testing.T, b *rawHost, at time.Time, cpu float64, spoil func(*resources.Minute)) {
	t.Helper()
	m := resources.Minute{Minute: at, Samples: 12, CPUs: 8, CPUAvgPct: &cpu, Load1: 1, MemTotal: 100 << 30, MemAvailableMin: 50 << 30}
	if spoil != nil {
		spoil(&m)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{Minutes: []resources.Minute{m}}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

type minuteHost struct {
	h     http.Handler
	d     dbtest.DB
	b     *rawHost
	clock *fakeClock
}

func newMinuteHost(t *testing.T) minuteHost {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	return minuteHost{h, d, sendReport(t, h, wfReport()), clock}
}

func (f minuteHost) override(t *testing.T, body string) {
	t.Helper()
	if rec := call(t, f.h, http.MethodPut, "/api/hosts/host-1/admission", body, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("override = %d %s", rec.Code, rec.Body)
	}
}

func (f minuteHost) want(t *testing.T, run, status, reason string) {
	t.Helper()
	got, why := runField(t, f.h, run, "status"), runField(t, f.h, run, "queue_reason").(string)
	if got != status || !strings.Contains(why, reason) {
		t.Errorf("run is %v (%q), want %s (%q)", got, why, status, reason)
	}
}

// TestAMinuteThatIsNotCompleteStartsNoRun: several runs at once, light ones (a finder's) and ones on
// an empty host among them, wait while the host's minutes have no reading of one of the four values,
// and start with the first complete minute.
func TestAMinuteThatIsNotCompleteStartsNoRun(t *testing.T) {
	t.Parallel()
	for name, tc := range unread {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMinuteHost(t)
			sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, tc.spoil)
			runs := []string{startRun(t, f.h, createWorkflow(t, f.h, workflow.Starting), "light")}
			wf := fixedWorkflow(t, f.h)
			for range 3 {
				runs = append(runs, startRun(t, f.h, wf, "anything"))
			}
			why := "host-1 takes no work: it has sent no complete measurement in the last 30 minutes (its newest has no reading of its " + tc.says + ")"
			for _, run := range runs {
				f.want(t, run, "queued", why)
			}
			f.clock.Add(time.Minute)
			sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, tc.spoil) // the queue's own pass
			for _, run := range runs {
				f.want(t, run, "queued", why)
			}
			f.clock.Add(time.Minute)
			sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, nil)
			for _, run := range runs {
				if s := runField(t, f.h, run, "status"); s == "queued" {
					t.Errorf("still queued after a complete minute: %v", runField(t, f.h, run, "queue_reason"))
				}
			}
		})
	}
}

// TestTheNewestCompleteMinuteCountsWhileItIsFresh: a complete minute before the incomplete one
// decides, room or not, for as long as a measurement is fresh.
func TestTheNewestCompleteMinuteCountsWhileItIsFresh(t *testing.T) {
	t.Parallel()
	for name, tc := range unread {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMinuteHost(t)
			wf := fixedWorkflow(t, f.h)
			at := f.clock.Now().Add(-2 * time.Minute)
			sendMinute(t, f.b, at, 97, nil)
			sendMinute(t, f.b, at.Add(time.Minute), 10, tc.spoil)
			run := startRun(t, f.h, wf, "busy")
			f.want(t, run, "queued", "CPU 97% now")

			f.clock.Add(3 * time.Minute)
			sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, tc.spoil)
			f.want(t, run, "queued", "waiting for a complete measurement from host-1 (its newest has no reading of its "+
				tc.says+"; its newest complete one is from "+at.Format(time.RFC3339)+")")

			at = f.clock.Now()
			sendMinute(t, f.b, at, 10, nil)
			f.want(t, run, "starting", "")
			f.clock.Add(2 * time.Minute)
			sendMinute(t, f.b, at.Add(time.Minute), 10, tc.spoil)
			f.want(t, startRun(t, f.h, wf, "quiet"), "starting", "")
		})
	}
}

// TestAHostOutOfMemoryIsMeasured: no memory available, beside a reading of memory pressure, is a
// Linux host that has none left, whatever else the minute has no reading of. The roomier minute
// before it starts none of several runs there, light ones included.
func TestAHostOutOfMemoryIsMeasured(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(*resources.Minute){
		"complete":  func(*resources.Minute) {},
		"CPU count": unread["CPU count"].spoil,
		"CPU use":   unread["CPU use"].spoil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMinuteHost(t)
			sendMinute(t, f.b, f.clock.Now().Add(-2*time.Minute), 10, nil)
			sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, func(m *resources.Minute) {
				spoil(m)
				pressure := 97.0
				m.MemAvailableMin, m.PSIMemSome = 0, &pressure
			})
			f.want(t, startRun(t, f.h, createWorkflow(t, f.h, workflow.Starting), "light"), "queued", "memory 100% used now")
			wf := fixedWorkflow(t, f.h)
			for range 3 {
				f.want(t, startRun(t, f.h, wf, "anything"), "queued", "memory 100% used now")
			}
		})
	}
}

// TestAHostWithAFloorNeedsAMeasurement: a host with its own floor of free memory or CPUs takes no run,
// not even one with immediate priority or started by hand, without a fresh complete minute. Any other
// host stays open when it sends none, and starts those two whatever its minutes say.
func TestAHostWithAFloorNeedsAMeasurement(t *testing.T) {
	t.Parallel()
	minutes := map[string]struct {
		send func(*testing.T, minuteHost)
		says string
		open bool // without a floor
	}{
		"never sent": {func(*testing.T, minuteHost) {}, "has sent no measurement in the last 30 minutes", true},
		"silent for 40 minutes": {func(t *testing.T, f minuteHost) { sendMinute(t, f.b, f.clock.Now().Add(-40*time.Minute), 10, nil) },
			"has sent no measurement in the last 30 minutes", true},
		"not complete": {func(t *testing.T, f minuteHost) {
			sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, unread["everything"].spoil)
		}, "has sent no complete measurement in the last 30 minutes", false},
	}
	for override, floor := range map[string]bool{
		`{"reservedMemoryBytes":4294967296}`:                               true,
		`{"reservedCpus":2}`:                                               true,
		`{"maxConcurrentRuns":9,"reservedMemoryBytes":0,"reservedCpus":0}`: false,
		"": false,
	} {
		for name, tc := range minutes {
			t.Run(name+" "+override, func(t *testing.T) {
				t.Parallel()
				f := newMinuteHost(t)
				if override != "" {
					f.override(t, override)
				}
				tc.send(t, f)
				normal := startRun(t, f.h, fixedWorkflow(t, f.h), "normal")
				immediate := startRun(t, f.h, createWorkflowWithPriority(t, f.h, "Now", "/w/app", workflow.PriorityImmediate), "immediate")
				if !floor {
					if tc.open {
						f.want(t, normal, "starting", "")
					} else {
						f.want(t, normal, "queued", tc.says)
					}
					f.want(t, immediate, "starting", "")
					return
				}
				f.want(t, normal, "queued", tc.says)
				f.want(t, immediate, "queued", tc.says)
				rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+normal+"/start", `{}`, sameOriginFetch)
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.says) {
					t.Errorf("start by hand = %d %s", rec.Code, rec.Body)
				}
				sendMinute(t, f.b, f.clock.Now(), 10, nil)
				f.want(t, normal, "starting", "")
				f.want(t, immediate, "starting", "")
			})
		}
	}
}

// TestACPUFloorNeedsACPUReading: a host out of memory is measured without a reading of its CPUs, but
// its own floor of free CPUs is not: no run starts, by hand and with immediate priority included. The
// roomier minute before it does not count.
func TestACPUFloorNeedsACPUReading(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"CPU count", "CPU use"} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a minute before %v", missing, before), func(t *testing.T) {
				t.Parallel()
				f := newMinuteHost(t)
				f.override(t, `{"reservedCpus":2}`)
				if before {
					sendMinute(t, f.b, f.clock.Now().Add(-2*time.Minute), 10, nil)
				}
				sendMinute(t, f.b, f.clock.Now().Add(-time.Minute), 10, func(m *resources.Minute) {
					unread[missing].spoil(m)
					pressure := 97.0
					m.MemAvailableMin, m.PSIMemSome = 0, &pressure
				})
				why := "host-1 takes no work: it keeps CPUs free for other work, and its newest measurement has no reading of its " + missing
				normal := startRun(t, f.h, fixedWorkflow(t, f.h), "normal")
				immediate := startRun(t, f.h, createWorkflowWithPriority(t, f.h, "Now", "/w/app", workflow.PriorityImmediate), "immediate")
				f.want(t, normal, "queued", why)
				f.want(t, immediate, "queued", why)
				rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+normal+"/start", `{}`, sameOriginFetch)
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), why) {
					t.Errorf("start by hand = %d %s", rec.Code, rec.Body)
				}
				sendMinute(t, f.b, f.clock.Now(), 10, nil)
				f.want(t, normal, "starting", "")
				f.want(t, immediate, "starting", "")
			})
		}
	}
}

// TestAutoPlacementPassesOverAHostWithoutACompleteMinute: such a host has no room, for a new run and
// for one that waits.
func TestAutoPlacementPassesOverAHostWithoutACompleteMinute(t *testing.T) {
	t.Parallel()
	for name, tc := range unread {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t)
			at := f.clock.Now().Add(-time.Minute)
			sendMinute(t, f.streams["host-a"], at, 10, tc.spoil)
			sendMinute(t, f.streams["host-b"], at, 10, nil)
			_, run := startRunOn(t, f.h, f.wf, "first", "auto")
			if host, _ := runHost(t, f.h, run); host != "host-b" {
				t.Errorf("placed on %s, want host-b", host)
			}
			sendMinute(t, f.streams["host-b"], at, 97, nil)
			_, waits := startRunOn(t, f.h, f.wf, "second", "auto")
			sendMinute(t, f.streams["host-a"], at, 10, tc.spoil)
			if s := runField(t, f.h, waits, "status"); s != "queued" {
				t.Errorf("second is %v, want queued", s)
			}
			sendMinute(t, f.streams["host-b"], at, 10, nil)
			if host, _ := runHost(t, f.h, waits); host != "host-b" || runField(t, f.h, waits, "status") == "queued" {
				t.Errorf("second is on %s, want started on host-b", host)
			}
		})
	}
}

// TestTheHostsPagesSayNoReading: what a host could not read is not shown as 0, nor drawn.
func TestTheHostsPagesSayNoReading(t *testing.T) {
	t.Parallel()
	f := newMinuteHost(t)
	show := func(spoil func(*resources.Minute)) (hosts, monitoring string) {
		sendMinute(t, f.b, f.clock.Now(), 10, spoil)
		return get(t, f.h, "/hosts", nil).Body.String(), get(t, f.h, "/resources", nil).Body.String()
	}
	hosts, monitoring := show(unread["everything"].spoil)
	for page, body := range map[string]string{"/hosts": hosts, "/resources": monitoring} {
		if !strings.Contains(body, "CPU no reading · load no reading · RAM no reading") {
			t.Errorf("%s does not say what has no reading", page)
		}
	}
	for _, want := range []string{"CPUs: no reading", ">load no reading<", "swap no reading"} {
		if !strings.Contains(monitoring, want) {
			t.Errorf("/resources misses %q", want)
		}
	}
	for _, not := range []string{"0 CPUs", "load 0.0", "<title>memory used</title>", "<h3>Load</h3>"} {
		if strings.Contains(monitoring, not) {
			t.Errorf("/resources shows %q", not)
		}
	}
	if hosts, monitoring = show(unread["available memory"].spoil); !strings.Contains(hosts, "CPU 10% · load 1.0 · RAM no reading") || strings.Contains(monitoring, "<title>memory used</title>") {
		t.Error("available memory alone is not shown as no reading")
	}
	if hosts, monitoring = show(nil); strings.Contains(hosts+monitoring, "no reading") || !strings.Contains(hosts, "RAM 50.0/100.0 GB") {
		t.Error("a complete minute is not shown whole")
	}
}
