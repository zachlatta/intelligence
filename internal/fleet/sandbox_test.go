package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

func TestRecordPersistsSandboxCapability(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	err := r.Record(ctx, hostclient.Report{
		Name:        "docker-host",
		CollectedAt: now,
		Version:     "test",
		Paseo:       hostclient.PaseoStatus{Connected: true},
		Sandbox: &sandbox.Capability{
			Available:    true,
			Runtime:      "docker",
			DefaultImage: "intelligence-sandbox:latest",
			Providers:    []string{"claude", "codex"},
		},
	}, now)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	var avail bool
	var runtime, img, sErr string
	var providers []string
	if err := d.Owner.QueryRow(ctx, `SELECT container_available, container_runtime, container_default_image, container_providers, container_error FROM hosts WHERE name = 'docker-host'`).
		Scan(&avail, &runtime, &img, &providers, &sErr); err != nil {
		t.Fatalf("query hosts: %v", err)
	}
	if !avail || runtime != "docker" || img != "intelligence-sandbox:latest" || !slices.Equal(providers, []string{"claude", "codex"}) || sErr != "" {
		t.Fatalf("got (%v, %q, %q, %v, %q)", avail, runtime, img, providers, sErr)
	}
}
