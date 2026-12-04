package capacity

import (
	"context"
	"errors"
	"math"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseNvidiaSMI(t *testing.T) {
	t.Parallel()
	out := "0, GPU-1111aaaa-0000-0000-0000-000000000000, NVIDIA GeForce RTX 4090, 24564, Disabled\n" +
		"1, GPU-2222bbbb-0000-0000-0000-000000000000, NVIDIA A100-SXM4-80GB, 81920, Enabled\n" +
		"2, GPU-3333cccc-0000-0000-0000-000000000000, Tesla T4, 15360, [N/A]\n\n"
	gpus, err := parseNvidiaSMI(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []GPU{
		{Index: 0, UUID: "GPU-1111aaaa-0000-0000-0000-000000000000", Model: "NVIDIA GeForce RTX 4090", VRAMBytes: 24564 << 20},
		{Index: 1, UUID: "GPU-2222bbbb-0000-0000-0000-000000000000", Model: "NVIDIA A100-SXM4-80GB", VRAMBytes: 81920 << 20, MIG: true},
		{Index: 2, UUID: "GPU-3333cccc-0000-0000-0000-000000000000", Model: "Tesla T4", VRAMBytes: 15360 << 20},
	}
	if !reflect.DeepEqual(gpus, want) {
		t.Errorf("gpus = %+v\nwant %+v", gpus, want)
	}
	for _, bad := range []string{"0, GPU-x, model", "x, GPU-x, model, 10, Disabled", "0, , model, 10, Disabled", "0, GPU-x, model, ten, Disabled"} {
		if _, err := parseNvidiaSMI(bad); err == nil {
			t.Errorf("parseNvidiaSMI(%q) = nil error", bad)
		}
	}
}

func TestParseDockerInfo(t *testing.T) {
	t.Parallel()
	info, err := parseDockerInfo(`{"ServerVersion":"27.3.1","DockerRootDir":"/var/lib/docker","Runtimes":{"runc":{"path":"runc"},"nvidia":{"path":"nvidia-container-runtime"},"io.containerd.runc.v2":{}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if info.version != "27.3.1" || info.root != "/var/lib/docker" || !reflect.DeepEqual(info.runtimes, []string{"io.containerd.runc.v2", "nvidia", "runc"}) {
		t.Errorf("info = %+v", info)
	}
	if _, err := parseDockerInfo("not json"); err == nil {
		t.Error("bad JSON parsed")
	}
}

// fakeRun answers commands by name: out, or err; a name it does not know is not installed.
type fakeRun map[string]struct {
	out string
	err error
}

func (f fakeRun) run(_ context.Context, name string, _ ...string) ([]byte, error) {
	r, ok := f[name]
	if !ok {
		return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	return []byte(r.out), r.err
}

func TestDiscoverWithoutDockerOrGPUs(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := Discoverer{Home: home, Arch: "amd64", CPUs: 8, MemTotal: func() uint64 { return 32 << 30 }, Run: fakeRun{}.run,
		Settings: Settings{Pool: "default", Slots: 2, Labels: map[string]string{"site": "home"}}}
	r := d.Discover(context.Background())
	if r.Arch != "amd64" || r.CPUs != 8 || r.MemTotal != 32<<30 || r.DiskOf != "home" || r.DiskTotal == 0 ||
		r.DiskFree == 0 || r.DiskFree > r.DiskTotal || len(r.GPUs) != 0 || r.GPUError != "" || r.DockerVersion != "" ||
		len(r.Runtimes) != 0 || r.Slots != 2 || r.Labels["site"] != "home" || r.Pool != "default" ||
		r.SystemReserved != DefaultReserved {
		t.Errorf("report = %+v", r)
	}
	if err := r.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestDiscoverDockerAndGPUs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	d := Discoverer{Home: t.TempDir(), Arch: "amd64", CPUs: 32, MemTotal: func() uint64 { return 128 << 30 }, Run: fakeRun{
		"nvidia-smi": {out: "0, GPU-1111aaaa-0000-0000-0000-000000000000, NVIDIA GeForce RTX 4090, 24564, Disabled\n"},
		"docker":     {out: `{"ServerVersion":"27.3.1","DockerRootDir":"` + root + `","Runtimes":{"runc":{},"nvidia":{}}}`},
	}.run}
	r := d.Discover(context.Background())
	if len(r.GPUs) != 1 || r.GPUs[0].Model != "NVIDIA GeForce RTX 4090" || r.DockerVersion != "27.3.1" ||
		!reflect.DeepEqual(r.Runtimes, []string{"nvidia", "runc"}) || r.DiskOf != "docker" || r.DiskTotal == 0 {
		t.Errorf("report = %+v", r)
	}
}

func TestDiscoverSaysWhyGPUsCouldNotBeRead(t *testing.T) {
	t.Parallel()
	d := Discoverer{Home: t.TempDir(), Arch: "amd64", CPUs: 4, Run: fakeRun{
		"nvidia-smi": {out: "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver.", err: errors.New("exit status 9")},
		"docker":     {out: "Cannot connect to the Docker daemon", err: errors.New("exit status 1")},
	}.run}
	r := d.Discover(context.Background())
	if len(r.GPUs) != 0 || !strings.Contains(r.GPUError, "couldn't communicate with the NVIDIA driver") || r.DockerVersion != "" || r.DiskOf != "home" {
		t.Errorf("report = %+v", r)
	}
}

func TestSettingsFromEnv(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	s, err := SettingsFromEnv(env(nil))
	if err != nil || s.Pool != "default" || s.Slots != 0 || len(s.Labels) != 0 {
		t.Fatalf("defaults = %+v, %v", s, err)
	}
	s, err = SettingsFromEnv(env(map[string]string{"HOST_POOL": "gpu", "HOST_LABELS": " gpu=rtx4090, trust=private ,", "HOST_RUN_SLOTS": "3"}))
	if err != nil || s.Pool != "gpu" || s.Slots != 3 || !reflect.DeepEqual(s.Labels, map[string]string{"gpu": "rtx4090", "trust": "private"}) {
		t.Fatalf("settings = %+v, %v", s, err)
	}
	for _, bad := range []map[string]string{
		{"HOST_POOL": "Has Spaces"},
		{"HOST_LABELS": "novalue"},
		{"HOST_LABELS": "=x"},
		{"HOST_LABELS": "a=1,a=2"},
		{"HOST_LABELS": "UPPER=x"},
		{"HOST_RUN_SLOTS": "-1"},
		{"HOST_RUN_SLOTS": "many"},
	} {
		if _, err := SettingsFromEnv(env(bad)); err == nil {
			t.Errorf("SettingsFromEnv(%v) = nil error", bad)
		}
	}
}

func TestValidateRefusesWhatAServerShouldNotStore(t *testing.T) {
	t.Parallel()
	ok := Report{Arch: "amd64", CPUs: 4, Pool: "default", SystemReserved: DefaultReserved}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	many := make([]GPU, maxGPUs+1)
	for i := range many {
		many[i] = GPU{Index: i, UUID: "GPU-" + strings.Repeat("a", i+1)}
	}
	for name, mut := range map[string]func(*Report){
		"negative cpus":   func(r *Report) { r.CPUs = -1 },
		"negative slots":  func(r *Report) { r.Slots = -1 },
		"free over total": func(r *Report) { r.DiskTotal, r.DiskFree = 1, 2 },
		"bad pool":        func(r *Report) { r.Pool = "no spaces allowed" },
		"bad label key":   func(r *Report) { r.Labels = map[string]string{"Bad Key": "x"} },
		"long label":      func(r *Report) { r.Labels = map[string]string{"k": strings.Repeat("x", maxLabelValue+1)} },
		"gpu without id":  func(r *Report) { r.GPUs = []GPU{{Index: 0}} },
		"duplicate gpu":   func(r *Report) { r.GPUs = []GPU{{UUID: "GPU-a"}, {Index: 1, UUID: "GPU-a"}} },
		"too many gpus":   func(r *Report) { r.GPUs = many },
		"negative resv":   func(r *Report) { r.SystemReserved.CPUs = -1 },
		"bad runtime":     func(r *Report) { r.Runtimes = []string{"has space"} },
		"long arch":       func(r *Report) { r.Arch = strings.Repeat("x", 65) },
		// over bigint: the hosts columns would refuse it, and system_reserved (jsonb) would break
		// host_capacity's casts for the whole account
		"huge mem":           func(r *Report) { r.MemTotal = math.MaxInt64 + 1 },
		"huge disk":          func(r *Report) { r.DiskTotal, r.DiskFree = math.MaxUint64, 0 },
		"huge reserved mem":  func(r *Report) { r.SystemReserved.Mem = math.MaxInt64 + 1 },
		"huge reserved disk": func(r *Report) { r.SystemReserved.Disk = math.MaxUint64 },
		"huge vram":          func(r *Report) { r.GPUs = []GPU{{UUID: "GPU-a", VRAMBytes: math.MaxInt64 + 1}} },
	} {
		r := ok
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s: Validate = nil", name)
		}
	}
}

// loopRig drives a Loop by hand: each step, the stream's generation and what discovery finds.
type loopRig struct {
	mu        sync.Mutex
	gen       uint64
	connected bool
	found     Report
	sent      []Report
	refuse    error
	discovers int
}

func (r *loopRig) loop() *Loop {
	return &Loop{
		Discover: func(context.Context) Report {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.discovers++
			return r.found
		},
		Send: func(_ context.Context, rep Report) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.refuse != nil {
				return r.refuse
			}
			r.sent = append(r.sent, rep)
			return nil
		},
		Generation: func() (uint64, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.gen, r.connected
		},
		Logf: func(string, ...any) {},
	}
}

func TestLoopSendsOnEachStreamAndOnChange(t *testing.T) {
	t.Parallel()
	r := &loopRig{found: Report{Arch: "amd64", CPUs: 4, DiskTotal: 100 << 30, DiskFree: 50 << 30}}
	l := r.loop()
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	l.step(ctx, now) // not connected: nothing
	if len(r.sent) != 0 {
		t.Fatalf("sent while offline: %+v", r.sent)
	}
	r.connected, r.gen = true, 1
	l.step(ctx, now)
	l.step(ctx, now.Add(time.Second)) // same stream, same capacity: nothing more
	if len(r.sent) != 1 || r.discovers != 1 {
		t.Fatalf("sent %d, discovered %d; want 1, 1", len(r.sent), r.discovers)
	}
	// a little disk churn is not a change worth a frame
	r.found.DiskFree -= 100 << 20
	l.step(ctx, now.Add(DiscoverEvery))
	if len(r.sent) != 1 || r.discovers != 2 {
		t.Fatalf("sent %d, discovered %d; want 1, 2", len(r.sent), r.discovers)
	}
	// a new stream: the server may not have it
	r.gen = 2
	l.step(ctx, now.Add(DiscoverEvery+time.Second))
	if len(r.sent) != 2 || r.discovers != 2 {
		t.Fatalf("sent %d, discovered %d; want 2, 2", len(r.sent), r.discovers)
	}
	// a GPU appears
	r.found.GPUs = []GPU{{UUID: "GPU-a", Model: "m"}}
	l.step(ctx, now.Add(2*DiscoverEvery+time.Second))
	if len(r.sent) != 3 || len(r.sent[2].GPUs) != 1 {
		t.Fatalf("sent %+v", r.sent)
	}
}

func TestLoopDoesNotRetryARefusalOnTheSameStream(t *testing.T) {
	t.Parallel()
	r := &loopRig{connected: true, gen: 1, found: Report{CPUs: 4}, refuse: errors.New(`server refused a capacity: unexpected "capacity" frame`)}
	l := r.loop()
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	tries := 0
	send := l.Send
	l.Send = func(ctx context.Context, rep Report) error { tries++; return send(ctx, rep) }
	l.step(ctx, now)
	l.step(ctx, now.Add(time.Second))
	if tries != 1 {
		t.Fatalf("tried %d times on one stream, want 1 (an older server refuses the frame)", tries)
	}
	r.refuse, r.gen = nil, 2
	l.step(ctx, now.Add(2*time.Second))
	if tries != 2 || len(r.sent) != 1 {
		t.Fatalf("tries %d, sent %d after reconnect", tries, len(r.sent))
	}
}
