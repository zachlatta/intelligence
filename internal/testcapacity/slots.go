package testcapacity

import (
	"fmt"
	"runtime"
	"strconv"
)

const (
	// MinSlots is the minimum number of host-wide test slots (also used on small hosts, CI
	// runners, and V2 run containers).
	MinSlots = 2
	// MaxSlots is the ceiling for automatic host-wide slot scaling on large hosts.
	MaxSlots = 6

	maxOverrideSlots = 64
	slotsEnv         = "INTELLIGENCE_TEST_SLOTS"
)

// Slots returns how many heavy test commands this host runs at once: INTELLIGENCE_TEST_SLOTS when
// set, MinSlots in CI or a V2 run container, otherwise scaled from the host's CPUs and RAM via
// SlotsFor.
func Slots(getenv func(string) string) (int, error) {
	return resolveSlots(getenv, runtime.NumCPU(), hostMemoryBytes)
}

// SlotsFor returns the automatic host-wide slot count for a host with cpus logical CPUs and
// ramBytes of memory, clamped to [MinSlots, MaxSlots].
//
// Each slot budgets 6 CPUs and 15 GiB of visible RAM (about 16 GiB nominal after kernel/firmware
// reservations), keeping smaller hosts (<= 16 CPUs or <= 32 GiB RAM) at 2 slots while scaling up
// on larger hosts (24c/64 GiB -> 4, 64c/256 GiB -> 6). Unknown CPU or RAM counts stay at MinSlots.
func SlotsFor(cpus int, ramBytes uint64) int {
	const (
		cpusPerSlot = 6
		ramPerSlot  = 15 << 30
	)
	if cpus <= 0 || ramBytes == 0 {
		return MinSlots
	}
	byCPU := cpus / cpusPerSlot
	byRAM := int(min(ramBytes/ramPerSlot, uint64(MaxSlots)))
	return max(MinSlots, min(MaxSlots, min(byCPU, byRAM)))
}

func resolveSlots(getenv func(string) string, cpus int, mem func() uint64) (int, error) {
	if value := getenv(slotsEnv); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > maxOverrideSlots {
			return 0, fmt.Errorf("%s must be a positive integer between 1 and %d", slotsEnv, maxOverrideSlots)
		}
		return n, nil
	}
	if getenv("CI") != "" || getenv("INTELLIGENCE_RUNNER_IO") != "" {
		return MinSlots, nil
	}
	var ramBytes uint64
	if mem != nil {
		ramBytes = mem()
	}
	return SlotsFor(cpus, ramBytes), nil
}
