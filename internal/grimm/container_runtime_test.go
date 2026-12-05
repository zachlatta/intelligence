package grimm

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

const testRuntimeImage = "ghcr.io/acme/intelligence-runtime@sha256:1111111111111111111111111111111111111111111111111111111111111111"

// containerHost makes host-1 a V2 container host with room and publishes a runtime image.
func (r *rig) containerHost() {
	r.t.Helper()
	r.exec(`UPDATE hosts SET runtime = 'both', cpus = 16, mem_total = $1, disk_of = 'docker', disk_total = $2, disk_free = $2,
		docker_version = '27.3.1', runtimes = '{runc}', capacity_at = now(), online_since = now() - interval '1 hour' WHERE name = 'host-1'`,
		int64(64)<<30, int64(1024)<<30)
	r.exec(`INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions, gateway_ca_sha256,
			catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/intelligence-runtime', $2, '1', $3, 'linux/amd64', '{}', $4, '{}', now(), '{}', 'host-1', now())`,
		strings.SplitN(testRuntimeImage, "@", 2)[1], testRuntimeImage, strings.Repeat("a", 40), strings.Repeat("b", 64))
}

// With the switch off (the default), a container session is refused as before.
func TestContainerSessionsNeedTheServerSwitch(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.containerHost()
	_, err := r.s.CreateSession(t.Context(), r.acct, NewSession{Repo: "https://github.com/acme/app", Runtime: "container"})
	var bad *Error
	if err == nil || !errors.As(err, &bad) || bad.Status != 400 || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("container session with the switch off: %v", err)
	}
}

// A container session waits in its pool, is placed by the pool scheduler and launched as a run
// container keyed by its id; the V1 supervisor never drives it, and ending it removes its container.
func TestAContainerSessionIsPlacedLaunchedAndRemoved(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.containerHost()
	r.s.ContainerRuntime = true
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Repo: "https://github.com/acme/app", Runtime: "container", Title: "In a box"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT concat_ws('|', runtime, host, pool, container) FROM grimm_sessions WHERE id = $1`, id); got != "container||default|f" {
		t.Fatalf("session row %v", got)
	}
	if got := r.one(`SELECT coalesce(host, '-') FROM grimm_session_placements WHERE session_id = $1`, id); got != "-" {
		t.Fatalf("placement host %v before a pass", got)
	}
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("a container session queued host commands before it was placed: %+v", cs)
	}
	// The V1 supervisor leaves it alone, message or not.
	if _, err := r.s.Post(ctx, r.acct, id, "Hello"); err != nil {
		t.Fatal(err)
	}
	if hosts, err := r.s.Pass(ctx); err != nil || len(hosts) != 0 {
		t.Fatalf("supervisor: %v %v", hosts, err)
	}

	sched := &scheduler.Scheduler{DB: r.d.Owner, Now: r.clock, Logf: t.Logf, LaunchSession: r.s.LaunchContainer}
	if err := sched.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT host FROM grimm_sessions WHERE id = $1`, id); got != "host-1" {
		t.Fatalf("session placed on %v", got)
	}
	c := r.take(hostclient.RunContainerCreateKind)
	if c.Args["runId"] != id || c.Args["session"] != true || c.Args["image"] != testRuntimeImage ||
		c.Args["repo"] != "https://github.com/acme/app" || !strings.HasPrefix(c.Args["branch"].(string), "grimm/") || c.Args["generation"] != float64(0) {
		t.Fatalf("run_container_create %+v", c.Args)
	}
	if mem, _ := c.Args["memoryMb"].(float64); mem != 4096 {
		t.Errorf("memoryMb %v", c.Args["memoryMb"])
	}
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("other commands for a container session: %+v", cs)
	}
	if n := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'container_placed'`, id); n != int64(1) {
		t.Errorf("%v container_placed events", n)
	}

	if err := r.s.ArchiveSession(ctx, r.acct, id, true); err != nil {
		t.Fatal(err)
	}
	rm := r.take(hostclient.RunContainerRemoveKind)
	if rm.Args["runId"] != id {
		t.Fatalf("run_container_remove %+v", rm.Args)
	}
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("archiving a container session sent Paseo commands: %+v", cs)
	}
	if got := r.one(`SELECT status FROM grimm_sessions WHERE id = $1`, id); got != "archived" {
		t.Fatalf("status %v", got)
	}
}

// With no published runtime image the launch fails and the placement rolls back: the session waits.
func TestAContainerSessionWaitsWithoutARuntimeImage(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.containerHost()
	r.exec(`DELETE FROM runtime_images`)
	r.s.ContainerRuntime = true
	id, err := r.s.CreateSession(t.Context(), r.acct, NewSession{Repo: "https://github.com/acme/app", Runtime: "container"})
	if err != nil {
		t.Fatal(err)
	}
	sched := &scheduler.Scheduler{DB: r.d.Owner, Now: r.clock, Logf: t.Logf, LaunchSession: r.s.LaunchContainer}
	if err := sched.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "runtime image") {
		t.Fatalf("pass: %v", err)
	}
	if got := r.one(`SELECT coalesce(host, '-') FROM grimm_session_placements WHERE session_id = $1`, id); got != "-" {
		t.Fatalf("placed on %v without an image", got)
	}
	if cs := r.commands(); len(cs) != 0 {
		t.Fatalf("commands %+v", cs)
	}
}

func TestContainerSessionRefusals(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.containerHost()
	r.s.ContainerRuntime = true
	for _, c := range []struct {
		n      NewSession
		status int
		want   string
	}{
		{NewSession{Repo: "/w/app", Runtime: "container"}, 400, "https"},
		{NewSession{Runtime: "container"}, 400, "repository"},
		{NewSession{Repo: "https://github.com/acme/app", Runtime: "container", Sandbox: true}, 400, "sandbox"},
		{NewSession{Repo: "https://github.com/acme/app", Runtime: "container", Host: "elsewhere"}, 400, "not one of your hosts"},
		{NewSession{Repo: "https://github.com/acme/app", Runtime: "container", Pool: "gpu"}, 409, "no host"},
	} {
		_, err := r.s.CreateSession(t.Context(), r.acct, c.n)
		var bad *Error
		if err == nil || !errors.As(err, &bad) || bad.Status != c.status || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %d saying %q", c.n, err, c.status, c.want)
		}
	}
	if got := r.one(`SELECT count(*) FROM grimm_sessions`); got != int64(0) {
		t.Errorf("%v sessions after refusals", got)
	}
	// A named host pins it there.
	id, err := r.s.CreateSession(t.Context(), r.acct, NewSession{Repo: "https://github.com/acme/app", Runtime: "container", Host: "host-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT affinity FROM grimm_session_placements WHERE session_id = $1`, id); got != "host-1" {
		t.Errorf("affinity %v", got)
	}
}

// Ending a session whose placement committed after the session was first read still removes the
// container the placement started: the host is read again under the session's row lock.
func TestEndingAContainerSessionRemovesAContainerPlacedMeanwhile(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.containerHost()
	r.s.ContainerRuntime = true
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Repo: "https://github.com/acme/app", Runtime: "container"})
	if err != nil {
		t.Fatal(err)
	}
	stale := Session{ID: id, Account: r.acct, Runtime: "container"} // read before the placement: no host
	sched := &scheduler.Scheduler{DB: r.d.Owner, Now: r.clock, Logf: t.Logf, LaunchSession: r.s.LaunchContainer}
	if err := sched.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	r.take(hostclient.RunContainerCreateKind)
	if err := pgx.BeginFunc(ctx, r.d.Owner, func(tx pgx.Tx) error { return r.s.archiveContainerSession(ctx, tx, stale) }); err != nil {
		t.Fatal(err)
	}
	if rm := r.take(hostclient.RunContainerRemoveKind); rm.Args["runId"] != id {
		t.Fatalf("run_container_remove %+v", rm.Args)
	}
}
