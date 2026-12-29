// Package capacity is what a host has to give: its CPUs, memory, disk and GPUs, its container
// engine, the pool and labels it is placed by, and how many runs it takes at once. The host sends
// it up its stream in a capacity frame when the stream comes up and whenever it changes (Loop);
// the server keeps it on the host's row and in host_gpus, and host_capacity reads what is free.
//
// It is the input of V2's pool scheduler and changes nothing V1 does: the queue still
// admits by host minutes.
package capacity

import (
	"fmt"
	"math"
	"regexp"
	"sort"
)

// Report is one host's capacity, as sent in a capacity frame.
type Report struct {
	Arch     string `json:"arch"`     // GOARCH: amd64, arm64
	CPUs     int    `json:"cpus"`     // logical CPUs
	MemTotal uint64 `json:"memTotal"` // bytes
	// DiskOf says which filesystem DiskTotal and DiskFree measure: "docker" (Docker's data root,
	// where containers and images go) or "home" (the host's home, without a usable Docker).
	DiskOf    string `json:"diskOf,omitempty"`
	DiskTotal uint64 `json:"diskTotal"`
	DiskFree  uint64 `json:"diskFree"` // available to an ordinary user
	GPUs      []GPU  `json:"gpus,omitempty"`
	// GPUError is why the host's GPUs could not be read (nvidia-smi is installed but failed), ""
	// when they were, or the host has no NVIDIA tools.
	GPUError      string   `json:"gpuError,omitempty"`
	DockerVersion string   `json:"dockerVersion,omitempty"` // "" without a Docker engine the host can use
	Runtimes      []string `json:"runtimes,omitempty"`      // the engine's OCI runtimes: runc, runsc, nvidia, ...
	// Pool and Labels place the host (HOST_POOL, HOST_LABELS); Pool "" is "default".
	Pool   string            `json:"pool,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	// Slots is how many runs the host takes at once (HOST_RUN_SLOTS); 0 sets no limit of its own.
	Slots int `json:"slots,omitempty"`
	// SystemReserved is kept for the OS and the host's own daemons, never given to runs.
	SystemReserved Reserved `json:"systemReserved"`
	// Runner reports whether HOST_RUNNER=on is active on this host (nil for older host clients).
	Runner *bool `json:"runner,omitempty"`
}

// GPU is a whole device by UUID, as V2 assigns them: two runs share one only when the
// host lists MIG slices as their own devices.
type GPU struct {
	Index     int    `json:"index"`
	UUID      string `json:"uuid"`
	Model     string `json:"model"`
	VRAMBytes uint64 `json:"vramBytes"`
	MIG       bool   `json:"mig,omitempty"` // MIG mode is on: the device is split into slices
}

// Reserved never goes to runs: a scheduler subtracts it from capacity before anything else.
type Reserved struct {
	CPUs float64 `json:"cpus"`
	Mem  uint64  `json:"mem"`  // bytes
	Disk uint64  `json:"disk"` // bytes
}

// DefaultReserved is what a host keeps for itself: 1 CPU, 2 GiB of memory and 20 GiB of disk.
var DefaultReserved = Reserved{CPUs: 1, Mem: 2 << 30, Disk: 20 << 30}

// DefaultPool is the pool of a host that names none.
const DefaultPool = "default"

// Bounds on what a server stores from a host.
const (
	maxGPUs       = 64
	maxLabels     = 64
	maxRuntimes   = 16
	maxLabelValue = 255
	maxText       = 64
	maxModel      = 255
	maxGPUError   = 1024
	// maxBytes is bigint's largest: hosts and host_gpus keep bytes as bigint, and host_capacity
	// casts system_reserved's to it, so one larger would break the view for the host's account.
	maxBytes = math.MaxInt64
)

// namePattern is a pool, label key or runtime name: lowercase, digits and . _ - /, starting
// with a letter or digit, at most 63 characters.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,62}$`)

// Validate says what is wrong with a report a host sent, so the server refuses it whole.
func (r Report) Validate() error {
	switch {
	case r.CPUs < 0:
		return fmt.Errorf("cpus %d is negative", r.CPUs)
	case r.Slots < 0:
		return fmt.Errorf("slots %d is negative", r.Slots)
	case r.MemTotal > maxBytes || r.DiskTotal > maxBytes || r.SystemReserved.Mem > maxBytes || r.SystemReserved.Disk > maxBytes:
		return fmt.Errorf("memTotal, diskTotal and systemReserved are at most %d bytes", uint64(maxBytes))
	case r.DiskFree > r.DiskTotal:
		return fmt.Errorf("disk free %d is more than its total %d", r.DiskFree, r.DiskTotal)
	case len(r.Arch) > maxText || len(r.DiskOf) > maxText || len(r.DockerVersion) > maxText:
		return fmt.Errorf("arch, diskOf and dockerVersion are at most %d bytes", maxText)
	case len(r.GPUError) > maxGPUError:
		return fmt.Errorf("gpuError is at most %d bytes", maxGPUError)
	case r.SystemReserved.CPUs < 0:
		return fmt.Errorf("reserved cpus %g is negative", r.SystemReserved.CPUs)
	case r.Pool != "" && !namePattern.MatchString(r.Pool):
		return fmt.Errorf("pool %q: want lowercase letters, digits and . _ - /", r.Pool)
	case len(r.Labels) > maxLabels:
		return fmt.Errorf("%d labels: at most %d", len(r.Labels), maxLabels)
	case len(r.Runtimes) > maxRuntimes:
		return fmt.Errorf("%d runtimes: at most %d", len(r.Runtimes), maxRuntimes)
	case len(r.GPUs) > maxGPUs:
		return fmt.Errorf("%d GPUs: at most %d", len(r.GPUs), maxGPUs)
	}
	for k, v := range r.Labels {
		if err := checkLabel(k, v); err != nil {
			return err
		}
	}
	for _, rt := range r.Runtimes {
		if !namePattern.MatchString(rt) {
			return fmt.Errorf("runtime %q: want lowercase letters, digits and . _ - /", rt)
		}
	}
	seen := map[string]bool{}
	for _, g := range r.GPUs {
		switch {
		case g.UUID == "" || len(g.UUID) > maxText:
			return fmt.Errorf("GPU %d: want a uuid of at most %d bytes", g.Index, maxText)
		case seen[g.UUID]:
			return fmt.Errorf("GPU %s twice", g.UUID)
		case g.Index < 0 || len(g.Model) > maxModel || g.VRAMBytes > maxBytes:
			return fmt.Errorf("GPU %s: bad index, model or vramBytes", g.UUID)
		}
		seen[g.UUID] = true
	}
	return nil
}

func checkLabel(k, v string) error {
	if !namePattern.MatchString(k) {
		return fmt.Errorf("label %q: want a key of lowercase letters, digits and . _ - /", k)
	}
	if len(v) > maxLabelValue {
		return fmt.Errorf("label %q: its value is over %d bytes", k, maxLabelValue)
	}
	return nil
}

// sortGPUs orders GPUs by index, then uuid.
func sortGPUs(g []GPU) {
	sort.Slice(g, func(i, j int) bool {
		if g[i].Index != g[j].Index {
			return g[i].Index < g[j].Index
		}
		return g[i].UUID < g[j].UUID
	})
}
