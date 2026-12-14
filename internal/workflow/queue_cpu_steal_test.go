package workflow

import (
	"strings"
	"testing"
)

func TestQueueCPUExplanationsShowExecutingVsStealAndPreserveAdmission(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)

	t.Run("cpu limit keeps stolen time busy and explains executing vs steal", func(t *testing.T) {
		t.Parallel()
		// 43% executing + 32% stolen = 75% non-idle; +10% for this run = 85% >= 85% limit.
		// If stolen time were treated as free capacity, 43% + 10% = 53% would wrongly admit.
		c := capacity{
			host:   "vm-1",
			limits: DefaultLimits(),
			cpuRun: 10,
			m: minute{
				CPUs:     8,
				CPU:      ptrFloat(75),
				CPUSteal: ptrFloat(32),
				MemTotal: 32 * g,
				MemMin:   24 * g,
			},
		}
		reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
		if reason == "" {
			t.Fatal("expected run to queue: stolen CPU must not count as free capacity")
		}
		for _, want := range []string{
			"CPU 75% now (43% executing, 32% steal)",
			"about 85% with this one",
			"(queues at 85%)",
		} {
			if !strings.Contains(reason, want) {
				t.Errorf("reason = %q, want %q", reason, want)
			}
		}
	})

	t.Run("reserved CPUs floor keeps stolen time busy and explains executing vs steal", func(t *testing.T) {
		t.Parallel()
		limits, ov := applyHostOverride(DefaultLimits(), &HostAdmissionOverride{
			ReservedCPUs: ptrFloat(2),
		})
		// 8 CPUs, 70% busy (38% executing + 32% steal) + 10% = 80% => 1.6 CPUs free < 2.0 reserved.
		c := capacity{
			host:      "vm-1",
			limits:    limits,
			overrides: ov,
			cpuRun:    10,
			m: minute{
				CPUs:     8,
				CPU:      ptrFloat(70),
				CPUSteal: ptrFloat(32),
				MemTotal: 32 * g,
				MemMin:   24 * g,
			},
		}
		reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
		if reason == "" {
			t.Fatal("expected reserved CPUs floor to block when stolen CPU leaves < 2 free CPUs")
		}
		for _, want := range []string{
			"CPU 70% now (38% executing, 32% steal)",
			"leaves 1.6 of 8 CPUs free",
			"host override reserves 2.0 CPUs",
		} {
			if !strings.Contains(reason, want) {
				t.Errorf("reason = %q, want %q", reason, want)
			}
		}
	})

	t.Run("load limit notes executing vs steal when cpu limit did not trigger", func(t *testing.T) {
		t.Parallel()
		c := capacity{
			host:    "vm-1",
			limits:  DefaultLimits(),
			cpuRun:  10,
			loadRun: 0.15,
			m: minute{
				CPUs:     8,
				CPU:      ptrFloat(70),
				CPUSteal: ptrFloat(32),
				Load1:    12.8, // 1.60 per CPU
				MemTotal: 32 * g,
				MemMin:   24 * g,
			},
		}
		reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
		if !strings.Contains(reason, "load 1.60 per CPU now") || !strings.Contains(reason, "CPU 70%: 38% executing, 32% steal") {
			t.Errorf("load reason = %q, want load + CPU executing/steal context", reason)
		}
	})

	t.Run("load limit does not duplicate steal when cpu limit also triggered", func(t *testing.T) {
		t.Parallel()
		c := capacity{
			host:    "vm-1",
			limits:  DefaultLimits(),
			cpuRun:  10,
			loadRun: 0.15,
			m: minute{
				CPUs:     8,
				CPU:      ptrFloat(75),
				CPUSteal: ptrFloat(32),
				Load1:    12.8, // 1.60 per CPU
				MemTotal: 32 * g,
				MemMin:   24 * g,
			},
		}
		reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
		if strings.Count(reason, "32% steal") != 1 {
			t.Errorf("expected steal breakdown once, got: %q", reason)
		}
	})

	t.Run("negligible or nil steal omits steal parenthetical", func(t *testing.T) {
		t.Parallel()
		for _, steal := range []*float64{nil, ptrFloat(0), ptrFloat(0.4)} {
			c := capacity{
				host:   "bare-1",
				limits: DefaultLimits(),
				cpuRun: 10,
				m: minute{
					CPUs:     8,
					CPU:      ptrFloat(80),
					CPUSteal: steal,
					MemTotal: 32 * g,
					MemMin:   24 * g,
				},
			}
			reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
			if !strings.Contains(reason, "CPU 80% now, about 90% with this one") || strings.Contains(reason, "steal") {
				t.Errorf("steal=%v: reason = %q", steal, reason)
			}
		}
	})
}
