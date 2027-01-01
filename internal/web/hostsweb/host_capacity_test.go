package hostsweb

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/capacity"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestCapacityFrameIsStoredAndReadableBySQL(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	b := sendReport(t, h, wfReport())
	rep := capacity.Report{Arch: "amd64", CPUs: 32, MemTotal: 128 << 30, DiskOf: "docker", DiskTotal: 2 << 40, DiskFree: 1 << 40,
		GPUs:          []capacity.GPU{{Index: 0, UUID: "GPU-aaaa", Model: "NVIDIA GeForce RTX 4090", VRAMBytes: 24 << 30}},
		DockerVersion: "27.3.1", Runtimes: []string{"nvidia", "runc"}, Pool: "gpu", Labels: map[string]string{"gpu": "rtx4090"},
		Slots: 2, SystemReserved: capacity.DefaultReserved}
	if ack := b.Call(hostclient.Frame{Type: hostclient.CapacityFrame, Capacity: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	code, r := sqlPost(t, h, q(`SELECT c.pool, c.runtime, c.lifecycle, c.cpus, c.gpus, c.slots, c.slots_free, h.gpus->0->>'model'
		FROM host_capacity c JOIN hosts h ON h.name = c.host WHERE c.host = 'host-1'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("host_capacity SQL = %d %+v", code, r)
	}
	row := r.Rows[0]
	if row[0] != "gpu" || row[1] != "paseo" || row[2] != "ready" || row[3] != float64(32) || row[4] != float64(1) ||
		row[5] != float64(2) || row[6] != float64(2) || row[7] != "NVIDIA GeForce RTX 4090" {
		t.Errorf("row = %v", row)
	}

	// a report the server should not store is refused, and the stream goes on
	bad := rep
	bad.Labels = map[string]string{"Not A Key": "x"}
	if ack := b.Call(hostclient.Frame{Type: hostclient.CapacityFrame, Capacity: &bad}); !strings.Contains(ack.Error, "label") {
		t.Errorf("bad labels: ack %+v", ack)
	}
	if ack := b.Call(hostclient.Frame{Type: hostclient.CapacityFrame}); !strings.Contains(ack.Error, "unexpected") {
		t.Errorf("empty capacity frame: ack %+v", ack)
	}
}
