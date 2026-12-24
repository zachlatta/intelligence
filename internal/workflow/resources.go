package workflow

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/zachlatta/intelligence/internal/scheduler"
)

// ContainerResources is what each run container of a V2 workflow asks for (Definition.Resources). A
// field left out (0) takes the pool scheduler's default. The scheduler books all three on the run's
// host; the container is capped at its CPUs and memory, and its disk is only booked. MB and GB are
// binary (1024), as Docker's and the scheduler's are.
type ContainerResources struct {
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int     `json:"memoryMB,omitempty"`
	DiskGB   int     `json:"diskGB,omitempty"`
}

// The least and most a workflow may ask for. The most is a typo guard within what a host's runner
// accepts (runner.CreateSpec.Validate); whether a host has it is the pool's to say when a run starts.
const (
	MinContainerCPUs     = 0.25
	MaxContainerCPUs     = 256
	MinContainerMemoryMB = 512
	MaxContainerMemoryMB = 1 << 20 // 1 TiB
	MinContainerDiskGB   = 1
	MaxContainerDiskGB   = 10240 // 10 TiB
)

// DefaultContainerResources is what a V2 run gets when its workflow names no resources.
func DefaultContainerResources() ContainerResources {
	return ContainerResources{CPUs: scheduler.DefaultCPUs, MemoryMB: int(scheduler.DefaultMem >> 20), DiskGB: int(scheduler.DefaultDisk >> 30)}
}

func (d Definition) checkResources() error {
	if d.Resources == nil || *d.Resources == (ContainerResources{}) {
		return nil
	}
	if !d.IsV2() {
		return errors.New("only a V2 workflow sets resources: a V1 run's agents run on the host itself, not in a container")
	}
	r := *d.Resources
	// Written so that NaN, which no comparison holds for, is refused.
	if r.CPUs != 0 && !(r.CPUs >= MinContainerCPUs && r.CPUs <= MaxContainerCPUs) { //nolint:staticcheck // QF1001: De Morgan would let NaN through
		return fmt.Errorf("resources.cpus %v: want %v to %d (or leave it out for the default)", r.CPUs, MinContainerCPUs, MaxContainerCPUs)
	}
	if r.MemoryMB != 0 && (r.MemoryMB < MinContainerMemoryMB || r.MemoryMB > MaxContainerMemoryMB) {
		return fmt.Errorf("resources.memoryMB %d: want %d to %d (or leave it out for the default)", r.MemoryMB, MinContainerMemoryMB, MaxContainerMemoryMB)
	}
	if r.DiskGB != 0 && (r.DiskGB < MinContainerDiskGB || r.DiskGB > MaxContainerDiskGB) {
		return fmt.Errorf("resources.diskGB %d: want %d to %d (or leave it out for the default)", r.DiskGB, MinContainerDiskGB, MaxContainerDiskGB)
	}
	return nil
}

// effectiveResources is d's resources with the defaults filled in.
func (d Definition) effectiveResources() ContainerResources {
	r := DefaultContainerResources()
	if d.Resources == nil {
		return r
	}
	if d.Resources.CPUs != 0 {
		r.CPUs = d.Resources.CPUs
	}
	if d.Resources.MemoryMB != 0 {
		r.MemoryMB = d.Resources.MemoryMB
	}
	if d.Resources.DiskGB != 0 {
		r.DiskGB = d.Resources.DiskGB
	}
	return r
}

// containerRequest is what a run of d asks its pool for, on host ("" for any).
func (d Definition) containerRequest(host string) scheduler.Request {
	r := d.effectiveResources()
	return scheduler.Request{Host: host, CPUs: r.CPUs, Mem: int64(r.MemoryMB) << 20, Disk: int64(r.DiskGB) << 30}
}

// ResourcesText is the size of d's run containers in words, for a reviewer, saying which parts are
// the defaults; "" for a V1 workflow, which has no containers.
func (d Definition) ResourcesText() string {
	if !d.IsV2() {
		return ""
	}
	var named ContainerResources
	if d.Resources != nil {
		named = *d.Resources
	}
	r := d.effectiveResources()
	cpus := strconv.FormatFloat(r.CPUs, 'f', -1, 64) + " CPUs"
	if r.CPUs == 1 {
		cpus = "1 CPU"
	}
	parts := []string{cpus, fmt.Sprintf("%d MB memory", r.MemoryMB), fmt.Sprintf("%d GB disk", r.DiskGB)}
	for i, isDefault := range []bool{named.CPUs == 0, named.MemoryMB == 0, named.DiskGB == 0} {
		if isDefault {
			parts[i] += " (default)"
		}
	}
	return strings.Join(parts, ", ")
}
