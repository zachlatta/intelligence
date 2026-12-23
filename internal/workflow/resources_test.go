package workflow

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/scheduler"
)

func v2WithResources(r *ContainerResources) Definition {
	d := onHost(clone(Starting))
	d.Runtime = RuntimeV2
	d.Resources = r
	return d
}

func TestContainerResourcesValidation(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		r    *ContainerResources
		want string // "" is valid
	}{
		"omitted":         {nil, ""},
		"empty":           {&ContainerResources{}, ""},
		"all":             {&ContainerResources{CPUs: 4, MemoryMB: 16384, DiskGB: 60}, ""},
		"fraction of cpu": {&ContainerResources{CPUs: 1.5}, ""},
		"only memory":     {&ContainerResources{MemoryMB: 8192}, ""},
		"least":           {&ContainerResources{CPUs: MinContainerCPUs, MemoryMB: MinContainerMemoryMB, DiskGB: MinContainerDiskGB}, ""},
		"most":            {&ContainerResources{CPUs: MaxContainerCPUs, MemoryMB: MaxContainerMemoryMB, DiskGB: MaxContainerDiskGB}, ""},
		"negative cpus":   {&ContainerResources{CPUs: -1}, "resources.cpus"},
		"NaN cpus":        {&ContainerResources{CPUs: math.NaN()}, "resources.cpus"},
		"infinite cpus":   {&ContainerResources{CPUs: math.Inf(1)}, "resources.cpus"},
		"-infinite cpus":  {&ContainerResources{CPUs: math.Inf(-1)}, "resources.cpus"},
		"tiny cpus":       {&ContainerResources{CPUs: 0.1}, "resources.cpus"},
		"huge cpus":       {&ContainerResources{CPUs: MaxContainerCPUs + 1}, "resources.cpus"},
		"negative memory": {&ContainerResources{MemoryMB: -4096}, "resources.memoryMB"},
		"tiny memory":     {&ContainerResources{MemoryMB: 511}, "resources.memoryMB"},
		"huge memory":     {&ContainerResources{MemoryMB: math.MaxInt}, "resources.memoryMB"},
		"negative disk":   {&ContainerResources{DiskGB: -1}, "resources.diskGB"},
		"huge disk":       {&ContainerResources{DiskGB: math.MaxInt}, "resources.diskGB"},
	} {
		err := v2WithResources(c.r).Validate()
		if c.want == "" && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, c.want)
		}
	}
}

func TestContainerResourcesNeedTheV2Runtime(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{"", RuntimeV1, RuntimePaseo} {
		d := v2WithResources(&ContainerResources{CPUs: 2})
		d.Runtime = runtime
		if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "only a V2 workflow sets resources") {
			t.Errorf("runtime %q: err = %v", runtime, err)
		}
		d.Resources = &ContainerResources{}
		if err := d.Validate(); err != nil {
			t.Errorf("runtime %q with empty resources: %v", runtime, err)
		}
	}
}

// Saved definitions keep their bytes: one that names no resources, or an empty object, saves none.
func TestContainerResourcesJSON(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(v2WithResources(&ContainerResources{CPUs: 2.5, MemoryMB: 8192, DiskGB: 40}))
	if err != nil || !strings.Contains(string(b), `"resources":{"cpus":2.5,"memoryMB":8192,"diskGB":40}`) {
		t.Fatalf("%v: %s", err, b)
	}
	d, err := Parse(b)
	if err != nil || d.Resources == nil || *d.Resources != (ContainerResources{CPUs: 2.5, MemoryMB: 8192, DiskGB: 40}) {
		t.Fatalf("round trip: %+v (%v)", d.Resources, err)
	}
	for _, r := range []*ContainerResources{nil, {}} {
		b, _ := json.Marshal(v2WithResources(r))
		d, err := Parse(b)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ = json.Marshal(d); strings.Contains(string(b), "resources") {
			t.Errorf("%+v is saved as resources: %s", r, b)
		}
	}
	b, _ = json.Marshal(v2WithResources(nil))
	for _, bad := range []string{`{"cpu":2}`, `{"memoryMB":4096.5}`, `{"cpus":"2"}`, `{"cpus":1e999}`} {
		if _, err := Parse([]byte(strings.TrimSuffix(string(b), "}") + `,"resources":` + bad + `}`)); err == nil {
			t.Errorf("resources %s is accepted", bad)
		}
	}
}

func TestContainerResourcesRequest(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		r    *ContainerResources
		cpus float64
		mem  int64
		disk int64
	}{
		"omitted": {nil, scheduler.DefaultCPUs, scheduler.DefaultMem, scheduler.DefaultDisk},
		"partial": {&ContainerResources{MemoryMB: 6144}, scheduler.DefaultCPUs, 6 << 30, scheduler.DefaultDisk},
		"all":     {&ContainerResources{CPUs: 0.5, MemoryMB: 1536, DiskGB: 5}, 0.5, 1536 << 20, 5 << 30},
		"most": {&ContainerResources{CPUs: MaxContainerCPUs, MemoryMB: MaxContainerMemoryMB, DiskGB: MaxContainerDiskGB},
			MaxContainerCPUs, int64(MaxContainerMemoryMB) * 1048576, int64(MaxContainerDiskGB) * 1073741824},
	} {
		got := v2WithResources(c.r).containerRequest("host-a")
		if got.Host != "host-a" || got.CPUs != c.cpus || got.Mem != c.mem || got.Disk != c.disk {
			t.Errorf("%s: %+v, want %v CPUs, %d and %d bytes", name, got, c.cpus, c.mem, c.disk)
		}
	}
}

func TestContainerResourcesText(t *testing.T) {
	t.Parallel()
	v1 := v2WithResources(nil)
	v1.Runtime = ""
	for want, d := range map[string]Definition{
		"": v1,
		"1 CPU (default), 4096 MB memory (default), 20 GB disk (default)": v2WithResources(nil),
		"2.5 CPUs, 4096 MB memory (default), 60 GB disk":                  v2WithResources(&ContainerResources{CPUs: 2.5, DiskGB: 60}),
	} {
		if got := d.ResourcesText(); got != want {
			t.Errorf("ResourcesText = %q, want %q", got, want)
		}
	}
}

// A model variant follows its source's resources, as it does the source's host and steps.
func TestVariantFollowsItsSourcesResources(t *testing.T) {
	t.Parallel()
	source := v2WithResources(&ContainerResources{CPUs: 2})
	variant := v2WithResources(nil)
	if variant.InheritsFrom(source) {
		t.Fatal("a variant without its source's resources counts as following it")
	}
	if got := variant.AsVariantOf(source); got.Resources == nil || got.Resources.CPUs != 2 || got.Resources == source.Resources {
		t.Fatalf("variant resources = %+v", got.Resources)
	}
}
