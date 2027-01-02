package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// host is a container host of a pool as one pass sees it: what it can give (host_capacity), what
// its placed runs have booked, and its GPUs. A pass books each run it places here as it goes.
type host struct {
	name, lifecycle, availability, arch, docker string
	durable                                     bool
	ephemeral, measured                         bool
	labels                                      map[string]string
	runtimes                                    []string
	allocCPUs                                   float64
	allocMem, allocDisk, diskFree               int64
	// measuredMem is what the newest complete minute (of the last 3), minute, had available less the reserves;
	// both are valid when measured.
	measuredMem int64
	minute      *time.Time
	// unread: no minute of the last 3 is complete (fleet.CompleteMinute), though the host sent some or
	// has its own floor of free memory or CPUs.
	unread     bool
	slots      *int
	activeRuns int
	pressure   float64 // max(PSI cpu some, PSI mem some) of the newest minute, %
	gpus       []gpu
	// What the host's placed, room-holding container runs booked; startingMem is the part of
	// bookedMem of runs still starting, which the newest minute cannot have measured yet.
	bookedCPUs            float64
	bookedMem, bookedDisk int64
	startingMem           int64
	// buildMem is what the making of a saved setup booked, which is in none of the above, and
	// measuredBuildMem what those that minute measured used in it, also of one that is over (BuildMemory).
	buildMem, measuredBuildMem int64
	hasCapacity                bool
	gpuReadFailed              bool
	capacityAt                 *time.Time
}

type gpu struct {
	uuid, model string
	idx         int
	vram        int64
	used        bool
}

// loadHosts reads account's container hosts of pool (runtime container or both) in name order, with
// their availability at now, what their room-holding container runs booked, and their GPUs.
func loadHosts(ctx context.Context, tx pgx.Tx, account int64, pool string, now time.Time) ([]*host, error) {
	rows, err := tx.Query(ctx, `SELECT c.host, c.lifecycle, host_availability(h, $3), coalesce(c.arch, ''), c.docker_version, h.ephemeral,
            coalesce(NOT h.intermittent AND NOT h.draining AND h.archived_at IS NULL
                AND h.stream_id IS NOT NULL AND h.pod_ready_at > $3 - interval '1 minute'
                AND c.capacity_at IS NOT NULL AND NOT EXISTS (SELECT FROM devbox_instances d WHERE d.host_name=h.name),false),
			c.labels, c.runtimes, c.capacity_at, c.gpu_error <> '', coalesce(c.allocatable_cpus, 0), coalesce(c.allocatable_mem, 0),
			coalesce(c.allocatable_disk, 0), coalesce(c.disk_free, 0), m.mem_available_min IS NOT NULL,
			coalesce(least(c.allocatable_mem, m.mem_available_min - (c.mem_total - c.allocatable_mem)), 0), c.slots, c.active_runs,
			coalesce(greatest(m.psi_cpu_some, m.psi_mem_some), 0), coalesce(NOT m.complete, (h.limits->>'reservedMemoryBytes')::bigint > 0 OR (h.limits->>'reservedCpus')::float8 > 0, false), m.minute
		FROM host_capacity c JOIN hosts h ON h.name = c.host
		LEFT JOIN LATERAL (
			SELECT hm.minute, hm.mem_available_min, hm.psi_cpu_some, hm.psi_mem_some, `+fleet.CompleteMinute+` AS complete FROM host_minutes hm
			WHERE hm.host = h.name AND hm.minute > $3::timestamptz - interval '3 minutes' ORDER BY complete DESC, hm.minute DESC LIMIT 1
		) m ON c.capacity_at IS NOT NULL
		WHERE c.pool = $2 AND c.runtime IN ('container', 'both')
		  AND EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.name AND k.account_id = $1)
		ORDER BY c.host`, account, pool, now)
	if err != nil {
		return nil, err
	}
	hosts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*host, error) {
		h := &host{}
		var labels []byte
		var pressure float64
		err := row.Scan(&h.name, &h.lifecycle, &h.availability, &h.arch, &h.docker, &h.ephemeral, &h.durable, &labels, &h.runtimes, &h.capacityAt, &h.gpuReadFailed,
			&h.allocCPUs, &h.allocMem, &h.allocDisk, &h.diskFree, &h.measured, &h.measuredMem, &h.slots, &h.activeRuns, &pressure, &h.unread, &h.minute)
		if err != nil {
			return nil, err
		}
		h.hasCapacity = h.capacityAt != nil
		h.pressure = pressure
		return h, json.Unmarshal(labels, &h.labels)
	})
	if err != nil || len(hosts) == 0 {
		return hosts, err
	}
	byName := map[string]*host{}
	names := make([]string, len(hosts))
	for i, h := range hosts {
		byName[h.name], names[i] = h, h.name
	}
	// What placed, room-holding container runs booked.
	booked, err := tx.Query(ctx, `SELECT p.host, sum(p.req_cpus), sum(p.req_mem + p.services_mem)::bigint, sum(p.req_disk)::bigint,
			coalesce(sum(p.req_mem + p.services_mem) FILTER (WHERE p.starting), 0)::bigint,
            count(*) FILTER (WHERE personal AND req_cpus>0)
		FROM pod_bookings p
		WHERE p.host = ANY($1)
		GROUP BY p.host`, names)
	if err != nil {
		return nil, err
	}
	for booked.Next() {
		var name string
		var c float64
		var m, d, st int64
		var personal int
		if err := booked.Scan(&name, &c, &m, &d, &st, &personal); err != nil {
			booked.Close()
			return nil, err
		}
		if h, ok := byName[name]; ok && h != nil {
			h.activeRuns += personal
			h.bookedCPUs, h.bookedMem, h.bookedDisk, h.startingMem = c, m, d, st
		}
	}
	booked.Close()
	if err := booked.Err(); err != nil {
		return nil, err
	}
	// The environment tries running there, booked as runs still starting are: whatever their run waits
	// for, and not yet in what the host measured.
	tries, err := tx.Query(ctx, `SELECT host, sum(mem)::bigint FROM containers
		WHERE kind IN ('try', 'gate', 'land') AND host = ANY($1) AND finished_at IS NULL AND expires_at > $2 GROUP BY host`, names, now)
	if err != nil {
		return nil, err
	}
	var name string
	var mem int64
	if _, err := pgx.ForEachRow(tries, []any{&name, &mem}, func() error {
		if h, ok := byName[name]; ok && h != nil {
			h.bookedMem += mem
			h.startingMem += mem
		}
		return nil
	}); err != nil {
		return nil, err
	}
	builds, err := tx.Query(ctx, `SELECT host, mem FROM containers WHERE kind = 'build' AND host = ANY($1) AND finished_at IS NULL AND expires_at > $2`, names, now)
	if err != nil {
		return nil, err
	}
	if _, err := pgx.ForEachRow(builds, []any{&name, &mem}, func() error {
		if h, ok := byName[name]; ok && h != nil {
			h.buildMem += mem
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, h := range hosts {
		if h.minute == nil {
			continue
		}
		if h.measuredBuildMem, err = BuildMemory(ctx, tx, h.name, *h.minute); err != nil {
			return nil, err
		}
	}
	gpus, err := tx.Query(ctx, `SELECT h.name, g->>'uuid', (g->>'index')::int AS idx, g->>'model', (g->>'vramBytes')::bigint,
			EXISTS (SELECT 1 FROM pod_bookings p
			        WHERE p.host = h.name AND g->>'uuid' = ANY(p.gpu_uuids))
		FROM hosts h, jsonb_array_elements(h.gpus) g WHERE h.name = ANY($1) ORDER BY h.name, idx`, names)
	if err != nil {
		return nil, err
	}
	defer gpus.Close()
	for gpus.Next() {
		var name string
		var g gpu
		if err := gpus.Scan(&name, &g.uuid, &g.idx, &g.model, &g.vram, &g.used); err != nil {
			return nil, err
		}
		if h, ok := byName[name]; ok && h != nil {
			h.gpus = append(h.gpus, g)
		}
	}
	return hosts, gpus.Err()
}

// memoryMargin counts only on hosts whose memory is measured. Even an idle host
// cannot give this part of its allocatable memory to a starting run.
func (h *host) memoryMargin() int64 {
	if !h.measured {
		return 0
	}
	return int64(safetyShare * float64(h.allocMem))
}

// freeMem is the memory the host can still give: the tighter of its book (allocatable less what
// placed runs booked) and its newest minute (what was free, less what starting runs will take and a
// safety share). The room of a saved setup being made counts as free, for it goes when a run takes it (claim): it
// is not in the book, and what it used in that minute is given back.
func (h *host) freeMem() int64 {
	free := h.allocMem - h.bookedMem
	if h.measured {
		free = min(free, h.measuredMem+h.measuredBuildMem-h.startingMem-h.memoryMargin())
	}
	return max(free, 0)
}

// freeCPUs is the CPUs the host can still give by its book. A run's CPU request is a share, not a
// limit, so how busy the host measures only lowers its score (pressure).
func (h *host) freeCPUs() float64 { return max(h.allocCPUs-h.bookedCPUs, 0) }

func (h *host) freeDisk() int64 { return max(h.diskFree-h.bookedDisk, 0) }

func (g gpu) fits(req Request) bool {
	if g.vram < req.GPUMinVRAM {
		return false
	}
	if req.GPUModel == "" {
		return true
	}
	ok, err := path.Match(req.GPUModel, g.model)
	return err == nil && ok
}

func (h *host) matchesArch(req Request) bool {
	return req.Arch == "" || h.arch == req.Arch
}

func (h *host) labelReason(req Request) string {
	for k, v := range req.Labels {
		if got, ok := h.labels[k]; !ok || got != v {
			return fmt.Sprintf("lacks label %s=%s", k, v)
		}
	}
	return ""
}

// staticReason checks whether the host could take req if idle, given its latest report.
func (h *host) staticReason(req Request) string {
	switch {
	case h.docker == "":
		return "has no container engine"
	case !h.hasCapacity:
		return "has sent no capacity yet"
	case !h.matchesArch(req):
		return fmt.Sprintf("is %s, not %s", h.arch, req.Arch)
	case req.OCIRuntime != "" && !slices.Contains(h.runtimes, req.OCIRuntime):
		return fmt.Sprintf("has no %s runtime", req.OCIRuntime)
	}
	if why := h.labelReason(req); why != "" {
		return why
	}
	if req.GPUs > 0 {
		n := 0
		for _, g := range h.gpus {
			if g.fits(req) {
				n++
			}
		}
		if n < req.GPUs {
			return fmt.Sprintf("has %d GPU%s that fit, not %d", n, plural(n), req.GPUs)
		}
	}
	return h.sizeReason(req)
}

func (h *host) sizeReason(req Request) string {
	switch {
	case req.memory() > h.allocMem-h.memoryMargin():
		ceiling := h.allocMem - h.memoryMargin()
		return fmt.Sprintf("has %s memory to give in all (%d bytes), need %s (%d bytes)", gibs(ceiling), ceiling, gibs(req.memory()), req.memory())
	case req.CPUs > h.allocCPUs:
		return fmt.Sprintf("has %g CPUs to give in all, need %g", h.allocCPUs, req.CPUs)
	case req.Disk > h.allocDisk:
		return fmt.Sprintf("has %s disk to give in all, need %s", gibs(h.allocDisk), gibs(req.Disk))
	}
	return ""
}

// reason is why the host cannot take req now; "" when it can.
func (h *host) reason(req Request) string {
	if r := h.staticReason(req); r != "" {
		return r
	}
	switch {
	case h.lifecycle != "ready":
		return "is " + h.lifecycle
	case h.availability != "available":
		return "is " + h.availability
	case h.unread:
		return "has sent no complete measurement in the last 3 minutes"
	case h.slots != nil && h.activeRuns >= *h.slots:
		return fmt.Sprintf("has all %d run slot%s taken", *h.slots, plural(*h.slots))
	case req.memory() > h.freeMem():
		return fmt.Sprintf("only has %s memory free", gibs(h.freeMem()))
	case req.CPUs > h.freeCPUs():
		return fmt.Sprintf("only has %s CPUs free", cpus(h.freeCPUs()))
	case req.Disk > h.freeDisk():
		return fmt.Sprintf("only has %s disk free", gibs(h.freeDisk()))
	}
	if req.GPUs > 0 {
		n := 0
		for _, g := range h.gpus {
			if !g.used && g.fits(req) {
				n++
			}
		}
		if n < req.GPUs {
			return fmt.Sprintf("has %d of the %d GPU%s it needs free", n, req.GPUs, plural(req.GPUs))
		}
	}
	return ""
}

// score is how good a home the host is for req, with each weighted term.
func (h *host) score(req Request, sticky string, w Weights) (float64, map[string]float64) {
	fit := 0.0
	if h.allocMem > 0 {
		fit = float64(h.freeMem()-req.memory()) / float64(h.allocMem)
	}
	if h.ephemeral {
		fit = 1 - fit // pack burst hosts, so the emptiest can go idle and be torn down
	}
	terms := map[string]float64{"fit": w.Fit * fit}
	if !h.ephemeral {
		terms["owned"] = w.Owned
	}
	if h.pressure > 0 {
		terms["pressure"] = -w.Pressure * h.pressure / 100
	}
	if req.GPUs == 0 && slices.ContainsFunc(h.gpus, func(g gpu) bool { return !g.used }) {
		terms["gpu_hoarding"] = -w.GPUHoarding
	}
	if sticky != "" && sticky == h.name {
		terms["sticky"] = w.Sticky
	}
	// Add in one order: a map's varies, and so would the float sum and the tie-break by name.
	total := 0.0
	for _, k := range []string{"fit", "owned", "pressure", "gpu_hoarding", "sticky"} {
		total += terms[k]
	}
	return total, terms
}

// takeGPUs gives req its GPUs on the host, lowest index first.
func (h *host) takeGPUs(req Request) []string {
	var got []string
	for i := range h.gpus {
		if len(got) == req.GPUs {
			break
		}
		if g := &h.gpus[i]; !g.used && g.fits(req) {
			g.used = true
			got = append(got, g.uuid)
		}
	}
	return got
}

func (h *host) giveBack(uuids []string) {
	for i := range h.gpus {
		if slices.Contains(uuids, h.gpus[i].uuid) {
			h.gpus[i].used = false
		}
	}
}

// book counts a run just placed on the host.
func (h *host) book(req Request) {
	h.bookedCPUs += req.CPUs
	h.bookedMem += req.memory()
	h.bookedDisk += req.Disk
	h.startingMem += req.memory()
	h.activeRuns++
}
