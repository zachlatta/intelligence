package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/capacity"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
)

var ctx = context.Background()

const gib = int64(1) << 30

type fixture struct {
	t   *testing.T
	d   dbtest.DB
	now time.Time
	wf  string
	s   *Scheduler
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, d: dbtest.New(t), now: time.Now().UTC().Truncate(time.Second)}
	f.exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1'), (2, 'bo', 'x', 'role_2')`)
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES (1, 'Task', 1, $1, $1) RETURNING id::text`, f.now).Scan(&f.wf); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at) VALUES ($1, 1, 1, '{}', $2)`, f.wf, f.now)
	f.s = &Scheduler{DB: f.d.Owner, Now: func() time.Time { return f.now }, Logf: t.Logf}
	return f
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fixture) str(q string, args ...any) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(ctx, q, args...).Scan(&s); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (f *fixture) num(q string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.d.Owner.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// hostSpec is a host's row; zero fields take a connected 16-CPU, 64 GiB container host of account 1
// in the default pool.
type hostSpec struct {
	account   int64
	runtime   string
	pool      string
	labels    string
	arch      string
	cpus      int
	mem       int64
	ephemeral bool
	slots     int
	runtimes  string
	noDocker  bool
}

// gpus gives host these GPUs and no others, as its capacity report does.
func (f *fixture) gpus(host string, gpus ...capacity.GPU) {
	f.t.Helper()
	b, err := json.Marshal(append([]capacity.GPU{}, gpus...))
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE hosts SET gpus = $2 WHERE name = $1`, host, b)
}

func (f *fixture) host(name string, h hostSpec) {
	f.t.Helper()
	if h.account == 0 {
		h.account = 1
	}
	if h.runtime == "" {
		h.runtime = "container"
	}
	if h.pool == "" {
		h.pool = "default"
	}
	if h.labels == "" {
		h.labels = "{}"
	}
	if h.arch == "" {
		h.arch = "amd64"
	}
	if h.cpus == 0 {
		h.cpus = 16
	}
	if h.mem == 0 {
		h.mem = 64 * gib
	}
	if h.runtimes == "" {
		h.runtimes = "{runc}"
	}
	docker := "27.3.1"
	if h.noDocker {
		docker = ""
	}
	var slots *int
	if h.slots > 0 {
		slots = &h.slots
	}
	f.exec(`INSERT INTO hosts (name, last_seen, stream_id, online_since, runtime, pool, labels, arch, cpus, mem_total, disk_of,
		disk_total, disk_free, docker_version, runtimes, run_slots, capacity_at, ephemeral)
		VALUES ($1, $2::timestamptz, gen_random_uuid(), $2::timestamptz - interval '1 hour', $3, $4, $5, $6, $7, $8, 'docker', $9, $9, $10, $11, $12, $2, $13)`,
		name, f.now, h.runtime, h.pool, h.labels, h.arch, h.cpus, h.mem, 1024*gib, docker, h.runtimes, slots, h.ephemeral)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $3, $4)`, name, h.account, "k-"+name, f.now)
}

// run makes a run of account 1's workflow, on runtime, status queued; created ago before now.
func (f *fixture) run(runtime, host, title string, ago time.Duration) string {
	f.t.Helper()
	return f.str(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		VALUES (1, $1, 1, $2, $3, '', 'queued', $4, $5, $5) RETURNING id::text`, f.wf, host, title, runtime, f.now.Add(-ago))
}

// enqueue makes a container run and asks the scheduler to place it.
func (f *fixture) enqueue(title string, req Request, ago time.Duration) string {
	f.t.Helper()
	id := f.run("container", "", title, ago)
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return Enqueue(ctx, tx, id, req, f.now.Add(-ago)) }); err != nil {
		f.t.Fatalf("enqueue %s: %v", title, err)
	}
	return id
}

func (f *fixture) pass() {
	f.t.Helper()
	if err := f.s.Pass(ctx); err != nil {
		f.t.Fatalf("pass: %v", err)
	}
}

func (f *fixture) placedOn(run string) string {
	f.t.Helper()
	return f.str(`SELECT coalesce(host, '') FROM run_placements WHERE run_id = $1`, run)
}

func (f *fixture) runRow(run string) string {
	f.t.Helper()
	return f.str(`SELECT concat_ws('|', status, host, coalesce(pool, '-')) FROM workflow_runs WHERE id = $1`, run)
}

func (f *fixture) finish(run string) {
	f.t.Helper()
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, run, f.now)
}

func TestPlacesAContainerRunOnTheRoomiestEligibleHostAndLeavesV1Alone(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("v1-only", hostSpec{runtime: "paseo", mem: 512 * gib})
	f.host("gpu-pool", hostSpec{pool: "gpu", mem: 512 * gib})
	f.host("bos", hostSpec{account: 2, mem: 512 * gib})
	f.host("draining", hostSpec{mem: 512 * gib})
	f.exec(`UPDATE hosts SET lifecycle = 'draining' WHERE name = 'draining'`)
	f.host("offline", hostSpec{mem: 512 * gib})
	f.exec(`UPDATE hosts SET stream_id = NULL WHERE name = 'offline'`)
	f.host("no-docker", hostSpec{mem: 512 * gib, noDocker: true})
	f.host("small", hostSpec{mem: 16 * gib})
	f.host("big", hostSpec{runtime: "both", mem: 128 * gib})

	v1 := f.run("paseo", "v1-only", "a V1 run", time.Minute)
	v1Before := f.runRow(v1)
	run := f.enqueue("build", Request{CPUs: 2, Mem: 4 * gib, Disk: 20 * gib}, time.Minute)
	if got := f.runRow(run); got != "queued||default" {
		t.Fatalf("enqueued run: %s", got)
	}
	f.pass()

	if got := f.placedOn(run); got != "big" {
		t.Fatalf("placed on %q, want big (spread onto the roomiest owned host)", got)
	}
	if got := f.runRow(run); got != "starting|big|default" {
		t.Errorf("run row: %s", got)
	}
	if got := f.runRow(v1); got != v1Before {
		t.Errorf("V1 run changed: %s -> %s", v1Before, got)
	}
	var outcome, host, reason, candidates string
	if err := f.d.Owner.QueryRow(ctx, `SELECT outcome, host, reason, candidates::text FROM scheduler_decisions WHERE run_id = $1`, run).
		Scan(&outcome, &host, &reason, &candidates); err != nil {
		t.Fatal(err)
	}
	if outcome != "placed" || host != "big" {
		t.Errorf("decision %s %s %s", outcome, host, reason)
	}
	var cands []Candidate
	if err := json.Unmarshal([]byte(candidates), &cands); err != nil {
		t.Fatal(err)
	}
	why := map[string]string{}
	for _, c := range cands {
		why[c.Host] = c.Reason
		if c.Eligible != (c.Host == "big" || c.Host == "small") {
			t.Errorf("%s eligible = %v (%s)", c.Host, c.Eligible, c.Reason)
		}
	}
	for h, want := range map[string]string{
		"draining": "draining", "offline": "offline", "no-docker": "no container engine",
	} {
		if !strings.Contains(why[h], want) {
			t.Errorf("%s: reason %q, want %q", h, why[h], want)
		}
	}
	for _, h := range []string{"v1-only", "gpu-pool", "bos"} {
		if _, ok := why[h]; ok {
			t.Errorf("%s weighed: hosts outside the account, the pool or the container runtime are not candidates", h)
		}
	}
	if n := f.num(`SELECT count(*) FROM scheduler_decisions`); n != 1 {
		t.Errorf("%d decisions", n)
	}
}

func TestBooksRequestsQueuesWithTheBindingConstraintAndPlacesWhenRoomFrees(t *testing.T) {
	t.Parallel()
	f := setup(t)
	// 12 GiB less the 2 GiB system reserve: 10 GiB to give.
	f.host("only", hostSpec{mem: 12 * gib})
	a := f.enqueue("a", Request{CPUs: 1, Mem: 4 * gib}, 3*time.Minute)
	b := f.enqueue("b", Request{CPUs: 1, Mem: 4 * gib}, 2*time.Minute)
	c := f.enqueue("c", Request{CPUs: 1, Mem: 4 * gib}, time.Minute)
	f.pass()
	if f.placedOn(a) != "only" || f.placedOn(b) != "only" || f.placedOn(c) != "" {
		t.Fatalf("placed a=%q b=%q c=%q", f.placedOn(a), f.placedOn(b), f.placedOn(c))
	}
	reason := f.str(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, c)
	if !strings.Contains(reason, "needs 4.0 GiB memory") || !strings.Contains(reason, "only has 2.0 GiB") {
		t.Errorf("queue reason %q", reason)
	}
	if got := f.str(`SELECT queue_reason FROM run_placements WHERE run_id = $1`, c); got != reason {
		t.Errorf("placement reason %q", got)
	}
	// Another pass with nothing changed records no new decision.
	f.pass()
	if n := f.num(`SELECT count(*) FROM scheduler_decisions WHERE run_id = $1 AND outcome = 'queued'`, c); n != 1 {
		t.Errorf("%d queued decisions for c, want 1", n)
	}
	// A run in the waiting state (a human reply) holds no room.
	f.exec(`UPDATE workflow_runs SET status = 'waiting' WHERE id = $1`, a)
	f.pass()
	if f.placedOn(c) != "only" {
		t.Fatalf("c not placed once a stopped holding room")
	}
	if got := f.str(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, c); got != "" {
		t.Errorf("placed run keeps queue reason %q", got)
	}
}

func TestSlotsAndMeasuredMemoryBindToo(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("slotted", hostSpec{slots: 1})
	f.host("busy", hostSpec{})
	// busy's newest minute: 3 GiB available of its 64 (1 GiB once the 2 GiB system reserve is kept).
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('busy', date_trunc('minute', now()), 6, 16, 10, 1, $1, $2)`, 64*gib, 3*gib)
	a := f.enqueue("a", Request{CPUs: 1, Mem: 2 * gib}, 2*time.Minute)
	b := f.enqueue("b", Request{CPUs: 1, Mem: 2 * gib}, time.Minute)
	f.pass()
	if f.placedOn(a) != "slotted" || f.placedOn(b) != "" {
		t.Fatalf("a on %q, b on %q: busy has no room by measure and slotted one slot", f.placedOn(a), f.placedOn(b))
	}
	reason := f.str(`SELECT queue_reason FROM run_placements WHERE run_id = $1`, b)
	if !strings.Contains(reason, "slot") && !strings.Contains(reason, "memory") {
		t.Errorf("reason %q", reason)
	}
}

func TestFiltersOnLabelsArchRuntimeGPUsAndAffinity(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("plain", hostSpec{mem: 256 * gib})
	f.host("arm", hostSpec{arch: "arm64", labels: `{"zone": "home"}`})
	f.host("gvisor", hostSpec{runtimes: "{runc,runsc}"})
	f.host("gpubox", hostSpec{runtimes: "{runc,nvidia}"})
	f.gpus("gpubox", capacity.GPU{UUID: "GPU-a", Index: 0, Model: "NVIDIA GeForce RTX 4090", VRAMBytes: 24 << 30},
		capacity.GPU{UUID: "GPU-b", Index: 1, Model: "NVIDIA GeForce RTX 4090", VRAMBytes: 24 << 30},
		capacity.GPU{UUID: "GPU-c", Index: 2, Model: "NVIDIA T4", VRAMBytes: 16 << 30})

	label := f.enqueue("label", Request{CPUs: 1, Mem: gib, Labels: map[string]string{"zone": "home"}}, 9*time.Minute)
	arch := f.enqueue("arch", Request{CPUs: 1, Mem: gib, Arch: "arm64"}, 8*time.Minute)
	runsc := f.enqueue("runsc", Request{CPUs: 1, Mem: gib, OCIRuntime: "runsc"}, 7*time.Minute)
	pinned := f.enqueue("pinned", Request{CPUs: 1, Mem: gib, Host: "gvisor"}, 6*time.Minute)
	gpu1 := f.enqueue("gpu1", Request{CPUs: 1, Mem: gib, GPUs: 1, GPUMinVRAM: 20 * gib, GPUModel: "*4090"}, 5*time.Minute)
	gpu2 := f.enqueue("gpu2", Request{CPUs: 1, Mem: gib, GPUs: 1, GPUMinVRAM: 20 * gib}, 4*time.Minute)
	gpu3 := f.enqueue("gpu3", Request{CPUs: 1, Mem: gib, GPUs: 1, GPUMinVRAM: 20 * gib}, 3*time.Minute)
	cpu := f.enqueue("cpu", Request{CPUs: 1, Mem: gib}, 2*time.Minute)
	f.pass()

	for run, want := range map[string]string{label: "arm", arch: "arm", runsc: "gvisor", pinned: "gvisor", gpu1: "gpubox", gpu2: "gpubox", gpu3: "", cpu: "plain"} {
		if got := f.placedOn(run); got != want {
			t.Errorf("%s placed on %q, want %q", f.str(`SELECT title FROM workflow_runs WHERE id = $1`, run), got, want)
		}
	}
	got := f.str(`SELECT string_agg(u, ',' ORDER BY u) FROM run_placements, unnest(gpu_uuids) u WHERE run_id IN ($1, $2)`, gpu1, gpu2)
	if got != "GPU-a,GPU-b" {
		t.Errorf("GPUs given %s, want each 4090 once", got)
	}
	if reason := f.str(`SELECT queue_reason FROM run_placements WHERE run_id = $1`, gpu3); !strings.Contains(reason, "GPU") {
		t.Errorf("gpu3 reason %q", reason)
	}
	// The GPU comes back when its run ends.
	f.finish(gpu1)
	f.pass()
	if f.placedOn(gpu3) != "gpubox" {
		t.Errorf("gpu3 not placed once a GPU was free")
	}
}

func TestEnqueueRefusesWhatNoHostCanEverTake(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("plain", hostSpec{})
	try := func(runtime string, req Request) error {
		id := f.run(runtime, "", "x", 0)
		return pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return Enqueue(ctx, tx, id, req, f.now) })
	}
	if err := try("container", Request{CPUs: 1, Mem: gib, GPUs: 1}); !errors.Is(err, ErrNoEligibleHost) {
		t.Errorf("GPU run with no GPU host: %v", err)
	}
	if err := try("container", Request{CPUs: 1, Mem: gib, Pool: "elsewhere"}); !errors.Is(err, ErrNoEligibleHost) {
		t.Errorf("empty pool: %v", err)
	}
	if err := try("container", Request{CPUs: 1, Mem: 500 * gib}); !errors.Is(err, ErrNoEligibleHost) {
		t.Errorf("bigger than any host: %v", err)
	}
	if err := try("paseo", Request{CPUs: 1, Mem: gib}); !errors.Is(err, ErrNotContainer) {
		t.Errorf("paseo run: %v", err)
	}
	// A request with no numbers takes the defaults.
	id := f.run("container", "", "defaults", 0)
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return Enqueue(ctx, tx, id, Request{}, f.now) }); err != nil {
		t.Fatal(err)
	}
	if got := f.str(`SELECT concat_ws('|', req_cpus, req_mem, req_disk, pool) FROM run_placements WHERE run_id = $1`, id); got != "1|4294967296|21474836480|default" {
		t.Errorf("defaults: %s", got)
	}
	// A busy but able host does not refuse: the run waits.
	f.host("tiny", hostSpec{mem: 8 * gib})
	if err := try("container", Request{CPUs: 1, Mem: 5 * gib, Host: "tiny"}); err != nil {
		t.Errorf("pinned to tiny: %v", err)
	}
}

func TestALostHostsRunsArePlacedAgainOnceThenFail(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("first", hostSpec{mem: 256 * gib})
	f.host("second", hostSpec{mem: 128 * gib})
	f.host("comes-and-goes", hostSpec{mem: 32 * gib})
	f.exec(`UPDATE hosts SET intermittent = true WHERE name = 'comes-and-goes'`)
	run := f.enqueue("build", Request{CPUs: 2, Mem: 4 * gib}, time.Minute)
	f.pass()
	if f.placedOn(run) != "first" {
		t.Fatalf("placed on %q", f.placedOn(run))
	}
	f.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run)
	f.exec(`INSERT INTO run_credentials (account_id, run_id, host, container_id, token_hash, hard_expires_at)
		VALUES (1, $1, 'first', 'c1', sha256('\x01'::bytea), now() + interval '1 day')`, run)

	// Gone two minutes: offline, but not lost yet.
	f.exec(`UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name IN ('first', 'comes-and-goes')`, f.now.Add(-2*time.Minute))
	f.pass()
	if f.placedOn(run) != "first" || f.str(`SELECT lifecycle FROM hosts WHERE name = 'first'`) != "ready" {
		t.Fatalf("lost too soon")
	}
	// Gone six minutes: lost, and the run goes on second.
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name IN ('first', 'comes-and-goes')`, f.now.Add(-6*time.Minute))
	f.pass()
	if got := f.str(`SELECT string_agg(name || '=' || lifecycle, ',' ORDER BY name) FROM hosts`); got != "comes-and-goes=ready,first=lost,second=ready" {
		t.Errorf("lifecycles %s (an intermittent host is away, not lost)", got)
	}
	if got := f.placedOn(run); got != "second" {
		t.Fatalf("after loss placed on %q, want second", got)
	}
	if got := f.runRow(run); got != "starting|second|default" {
		t.Errorf("run row %s", got)
	}
	if got := f.str(`SELECT concat_ws('|', losses, lost_host) FROM run_placements WHERE run_id = $1`, run); got != "1|first" {
		t.Errorf("losses %s", got)
	}
	if got := f.str(`SELECT string_agg(outcome || ':' || host, ',' ORDER BY id) FROM scheduler_decisions WHERE run_id = $1`, run); got != "placed:first,lost:first,placed:second" {
		t.Errorf("decisions %s", got)
	}
	if got := f.str(`SELECT concat_ws('|', from_host, to_host, kind) FROM workflow_run_host_moves WHERE run_id = $1`, run); got != "first|second|reschedule" {
		t.Errorf("move %s", got)
	}
	if got := f.str(`SELECT revoke_reason FROM run_credentials WHERE run_id = $1`, run); got != "host_lost" {
		t.Errorf("credential revoke reason %q", got)
	}
	if n := f.num(`SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'host_lost'`, run); n != 1 {
		t.Errorf("%d host_lost events", n)
	}

	// first comes back: ready again, but the run stays where it is.
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $1 WHERE name = 'first'`, f.now)
	f.pass()
	if f.str(`SELECT lifecycle FROM hosts WHERE name = 'first'`) != "ready" || f.placedOn(run) != "second" {
		t.Errorf("after first came back: %s, run on %s", f.str(`SELECT lifecycle FROM hosts WHERE name = 'first'`), f.placedOn(run))
	}

	// Losing a second host fails the run.
	f.exec(`UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name = 'second'`, f.now.Add(-6*time.Minute))
	f.pass()
	var status, errText string
	var finished *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT status, error, finished_at FROM workflow_runs WHERE id = $1`, run).Scan(&status, &errText, &finished); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(errText, "second") || finished == nil {
		t.Errorf("after the second loss: %s %q %v", status, errText, finished)
	}
	if got := f.str(`SELECT outcome FROM scheduler_decisions WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run); got != "failed" {
		t.Errorf("last decision %s", got)
	}
}

func TestADrainingHostThatDropsLosesItsRunsButStaysDraining(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("old", hostSpec{mem: 256 * gib})
	f.host("new", hostSpec{mem: 32 * gib})
	run := f.enqueue("build", Request{CPUs: 1, Mem: gib}, time.Minute)
	f.pass()
	if f.placedOn(run) != "old" {
		t.Fatalf("placed on %q", f.placedOn(run))
	}
	f.exec(`UPDATE hosts SET lifecycle = 'draining' WHERE name = 'old'`)
	f.exec(`UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name = 'old'`, f.now.Add(-10*time.Minute))
	f.pass()
	if f.placedOn(run) != "new" {
		t.Errorf("run on %q after its draining host dropped", f.placedOn(run))
	}
	if got := f.str(`SELECT lifecycle || '|' || draining FROM hosts WHERE name = 'old'`); got != "draining|true" {
		t.Errorf("old: %s", got)
	}
}

func TestLaunchRunsInThePlacingTransaction(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("h", hostSpec{})
	var got []Placement
	f.s.Launch = func(_ context.Context, tx pgx.Tx, p Placement) error {
		var host string
		if err := tx.QueryRow(ctx, `SELECT host FROM run_placements WHERE run_id = $1`, p.RunID).Scan(&host); err != nil {
			return err
		}
		if host != p.Host {
			return errors.New("placement not visible in the launch transaction")
		}
		got = append(got, p)
		if p.Title == "refused" {
			return errors.New("launch refused")
		}
		return nil
	}
	ok := f.enqueue("ok", Request{CPUs: 1, Mem: gib}, 2*time.Minute)
	bad := f.enqueue("refused", Request{CPUs: 1, Mem: gib}, time.Minute)
	if err := f.s.Pass(ctx); err == nil || !strings.Contains(err.Error(), "launch refused") {
		t.Errorf("pass error %v", err)
	}
	if len(got) != 2 || got[0].RunID != ok || got[0].Host != "h" || got[0].Mem != gib {
		t.Errorf("launched %+v", got)
	}
	if f.placedOn(ok) != "h" || f.placedOn(bad) != "" {
		t.Errorf("ok on %q, refused on %q (a failed launch rolls its placement back)", f.placedOn(ok), f.placedOn(bad))
	}
}

func TestTheReadOnlyRoleReadsOnlyItsAccountsPlacements(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("h", hostSpec{})
	f.host("theirs", hostSpec{account: 2})
	f.enqueue("mine", Request{CPUs: 1, Mem: gib}, time.Minute)
	f.pass()
	mine, other := dbtest.Reader(t, f.d, "h"), dbtest.Reader(t, f.d, "theirs")
	for _, q := range []string{`SELECT count(*) FROM run_placements`, `SELECT count(*) FROM scheduler_decisions WHERE run_id IS NOT NULL`} {
		for _, c := range []struct {
			name string
			r    interface {
				QueryRow(context.Context, string, ...any) pgx.Row
			}
			want int64
		}{{"owner", mine, 1}, {"other", other, 0}} {
			var n int64
			if err := c.r.QueryRow(ctx, q).Scan(&n); err != nil {
				t.Fatalf("%s as %s: %v", q, c.name, err)
			}
			if n != c.want {
				t.Errorf("%s as %s: %d, want %d", q, c.name, n, c.want)
			}
		}
	}
	if _, err := mine.Exec(ctx, `DELETE FROM run_placements`); err == nil {
		t.Error("the read-only role deleted placements")
	}
}

// TestAContainerHostWithAFloorNeedsAMinute: a host with its own floor of free memory or CPUs takes no
// run by its book alone; one without a floor does.
func TestAContainerHostWithAFloorNeedsAMinute(t *testing.T) {
	t.Parallel()
	for floor, want := range map[string]string{"reservedMemoryBytes": "", "reservedCpus": "", "maxConcurrentRuns": "only"} {
		t.Run(floor, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.host("only", hostSpec{})
			f.exec(`UPDATE hosts SET limits = '{"` + floor + `": 2}' WHERE name = 'only'`)
			run := f.enqueue("a", Request{CPUs: 1, Mem: gib}, time.Minute)
			f.pass()
			if got := f.placedOn(run); got != want {
				t.Fatalf("placed on %q without a minute, want %q", got, want)
			}
			f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
				VALUES ('only', $1, 12, 16, 10, 1, $2, $2)`, f.now.Add(-time.Minute), 64*gib)
			f.pass()
			if got := f.placedOn(run); got != "only" {
				t.Errorf("placed on %q with a fresh complete minute", got)
			}
		})
	}
}

// TestAContainerHostOutOfMemoryTakesNoRun: no memory available beside a reading of memory pressure is
// real, so the roomier minute before it does not count, nor when the CPU use has no reading.
func TestAContainerHostOutOfMemoryTakesNoRun(t *testing.T) {
	t.Parallel()
	for name, floor := range map[string]string{"no floor": `{"note": "x"}`, "a CPU floor": `{"reservedCpus": 2}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.host("only", hostSpec{})
			f.exec(`UPDATE hosts SET limits = $1::jsonb WHERE name = 'only'`, floor)
			f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min, psi_mem_some)
				VALUES ('only', $1, 12, 16, 10, 1, $3, $3, 0), ('only', $2, 1, 16, NULL, 1, $3, 0, 97)`, f.now.Add(-90*time.Second), f.now.Add(-30*time.Second), 64*gib)
			run := f.enqueue("a", Request{CPUs: 1, Mem: gib}, time.Minute)
			f.pass()
			if got := f.placedOn(run); got != "" {
				t.Errorf("placed on %q, which is out of memory", got)
			}
		})
	}
}

// TestAContainerHostNeedsACompleteMinute: the newest complete minute of the last 3 says what is free;
// a host that sent minutes but none complete takes no run.
func TestAContainerHostNeedsACompleteMinute(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{
		"total memory": "mem_total = 0, mem_available_min = 0", "available memory": "mem_available_min = 0",
		"CPU count": "cpus = 0", "CPU use": "cpu_avg_pct = NULL",
		"everything": "mem_total = 0, mem_available_min = 0, cpus = 0, cpu_avg_pct = NULL",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.host("only", hostSpec{})
			minute := func(ago time.Duration) {
				f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
					VALUES ('only', $1, 12, 16, 10, 1, $2, $2)`, f.now.Add(-ago), 64*gib)
			}
			minute(30 * time.Second)
			f.exec(`UPDATE host_minutes SET ` + set)
			a := f.enqueue("a", Request{CPUs: 1, Mem: gib}, time.Minute)
			b := f.enqueue("b", Request{CPUs: 1, Mem: gib}, time.Minute)
			f.pass()
			if f.placedOn(a) != "" || f.placedOn(b) != "" {
				t.Fatalf("placed on %q and %q from a minute with no reading", f.placedOn(a), f.placedOn(b))
			}
			if why := f.str(`SELECT queue_reason FROM run_placements WHERE run_id = $1`, a); !strings.Contains(why, "has sent no complete measurement in the last 3 minutes") {
				t.Errorf("reason %q", why)
			}
			minute(90 * time.Second)
			f.pass()
			if f.placedOn(a) != "only" || f.placedOn(b) != "only" {
				t.Errorf("placed on %q and %q with a fresh complete minute", f.placedOn(a), f.placedOn(b))
			}
		})
	}
}

func TestSchedulerRunWakesOnFleetChanges(t *testing.T) {
	t.Parallel()
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := setup(t)
	f.host("box-1", hostSpec{})

	ch := fleet.NewChanges(f.d.Owner)
	go ch.Run(runCtx)
	ch.Ready(runCtx)
	f.s.Changes = ch

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.Run(runCtx, time.Hour)
	}()
	defer func() { cancel(); <-done }()

	// Give Run a moment to subscribe before enqueueing.
	time.Sleep(50 * time.Millisecond)

	// Enqueue emits a fleet notification that wakes Run immediately (not waiting 1 hour).
	runID := f.enqueue("wake-me", Request{CPUs: 1, Mem: gib}, time.Minute)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if f.placedOn(runID) == "box-1" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Scheduler.Run did not wake promptly on Enqueue fleet.Changes notification")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
