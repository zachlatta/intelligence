package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type grimmHostLimits struct {
	CPUPct     float64 `json:"cpu_pct"`
	MemPct     float64 `json:"mem_pct"`
	MemPeakPct float64 `json:"mem_peak_pct"`
	LoadPerCPU float64 `json:"load_per_cpu"`
}

type grimmHostSummary struct {
	Host                    string     `json:"host"`
	IsManager               bool       `json:"is_manager"`
	Online                  bool       `json:"online"`
	Available               bool       `json:"available"`
	Availability            string     `json:"availability"`
	Intermittent            bool       `json:"intermittent"`
	HasReading              bool       `json:"has_reading"`
	Fresh                   bool       `json:"fresh"`
	Minute                  *time.Time `json:"minute"`
	CPUs                    int        `json:"cpus"`
	CPUAvgPct               *float64   `json:"cpu_avg_pct"`
	CPUMaxPct               *float64   `json:"cpu_max_pct"`
	Load1                   *float64   `json:"load1"`
	Load5                   *float64   `json:"load5"`
	Load15                  *float64   `json:"load15"`
	Load1PerCPU             *float64   `json:"load1_per_cpu"`
	MemTotal                int64      `json:"mem_total"`
	MemAvailableMin         int64      `json:"mem_available_min"`
	MemUsedPct              *float64   `json:"mem_used_pct"`
	DiskUsedPct             *float64   `json:"disk_used_pct"`
	PSICPUSome              *float64   `json:"psi_cpu_some"`
	PSIMemSome              *float64   `json:"psi_mem_some"`
	PSIIOSome               *float64   `json:"psi_io_some"`
	OOMKillsMinute          int        `json:"oom_kills_minute"`
	RunningAgents           int        `json:"running_agents"`
	RunningRuns             int        `json:"running_runs"`
	WaitingRuns             int        `json:"waiting_runs"`
	QueuedRuns              int        `json:"queued_runs"`
	QueueHeadReason         string     `json:"queue_head_reason"`
	SessionWorkers          int        `json:"session_workers"`
	SessionRunningRuns      int        `json:"session_running_runs"`
	SessionQueuedRuns       int        `json:"session_queued_runs"`
	SessionPendingProposals int        `json:"session_pending_proposals"`
	AdmissionState          string     `json:"admission_state"`
	AdmissionFlags          []string   `json:"admission_flags"`
}

type grimmHostsPayload struct {
	ManagerHost string             `json:"manager_host"`
	Limits      grimmHostLimits    `json:"limits"`
	Hosts       []grimmHostSummary `json:"hosts"`
}

type grimmHostFilesystem struct {
	Mount     string   `json:"mount"`
	Device    string   `json:"device"`
	FSType    string   `json:"fs_type"`
	Total     int64    `json:"total"`
	Available int64    `json:"available"`
	UsedFrac  *float64 `json:"used_frac"`
}

type grimmHostOOM struct {
	At      time.Time `json:"at"`
	PID     int       `json:"pid"`
	Comm    string    `json:"comm"`
	AgentID string    `json:"agent_id"`
	AnonRSS int64     `json:"anon_rss"`
}

type grimmHostSessionAgent struct {
	Name         string    `json:"name"`
	Role         string    `json:"role"`
	AgentID      string    `json:"agent_id"`
	MemMax       int64     `json:"mem_max"`
	CPUSeconds   float64   `json:"cpu_seconds"`
	ProcessesMax int       `json:"processes_max"`
	LastMinute   time.Time `json:"last_minute"`
}

type grimmHostQueuedRun struct {
	RunID        string `json:"run_id"`
	Position     int    `json:"position"`
	Title        string `json:"title"`
	QueueReason  string `json:"queue_reason"`
	IsSessionRun bool   `json:"is_session_run"`
}

type grimmHostDetail struct {
	grimmHostSummary
	Limits        grimmHostLimits         `json:"limits"`
	Filesystems   []grimmHostFilesystem   `json:"filesystems"`
	RecentOOMs    []grimmHostOOM          `json:"recent_ooms"`
	SessionAgents []grimmHostSessionAgent `json:"session_agents"`
	QueuedList    []grimmHostQueuedRun    `json:"queued_list"`
}

func (a *app) grimmHostRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/grimm/sessions/{id}/hosts", a.read(a.grimmHostsList))
	mux.HandleFunc("GET /api/grimm/sessions/{id}/hosts/{host}", a.read(a.grimmHostDetailHandler))
}

func (a *app) workflowLimits() workflow.Limits {
	if a != nil && a.wf != nil {
		return a.wf.Limits
	}
	return workflow.DefaultLimits()
}

func toGrimmHostLimits(l workflow.Limits) grimmHostLimits {
	return grimmHostLimits{
		CPUPct:     l.CPUPct,
		MemPct:     l.MemPct,
		MemPeakPct: l.MemPeakPct,
		LoadPerCPU: l.LoadPerCPU,
	}
}

// computeHostAdmission classifies a host's admission readiness ("ok", "near", "full", or
// "unavailable") and returns the triggered flags against the live workflow admission limits.
func computeHostAdmission(h grimmHostSummary, limits workflow.Limits) (string, []string) {
	flags := []string{}
	unavailable := false
	if !h.Available {
		unavailable = true
		reason := h.Availability
		if reason == "" || reason == "available" {
			reason = "offline"
		}
		flags = append(flags, reason)
	}
	if h.HasReading && !h.Fresh {
		unavailable = true
		flags = append(flags, "stale")
	}

	full := false
	near := false
	if h.QueuedRuns > 0 {
		full = true
		flags = append(flags, "queued")
	}
	if h.HasReading && h.Fresh {
		if limits.CPUPct > 0 && h.CPUAvgPct != nil {
			if *h.CPUAvgPct >= limits.CPUPct {
				full = true
				flags = append(flags, "cpu")
			} else if *h.CPUAvgPct >= 0.82*limits.CPUPct {
				near = true
				flags = append(flags, "cpu")
			}
		}
		if limits.MemPct > 0 && h.MemUsedPct != nil {
			if *h.MemUsedPct >= limits.MemPct {
				full = true
				flags = append(flags, "mem")
			} else if *h.MemUsedPct >= 0.875*limits.MemPct {
				near = true
				flags = append(flags, "mem")
			}
		}
		if limits.LoadPerCPU > 0 && h.Load1PerCPU != nil {
			if *h.Load1PerCPU >= limits.LoadPerCPU {
				full = true
				flags = append(flags, "load")
			} else if *h.Load1PerCPU >= 0.75*limits.LoadPerCPU {
				near = true
				flags = append(flags, "load")
			}
		}
		if h.PSIMemSome != nil && *h.PSIMemSome >= 5 {
			near = true
			flags = append(flags, "psi")
		}
		if h.OOMKillsMinute > 0 {
			near = true
			flags = append(flags, "oom")
		}
	}

	switch {
	case unavailable:
		return "unavailable", flags
	case full:
		return "full", flags
	case near:
		return "near", flags
	default:
		return "ok", flags
	}
}

type sessionHostCounts struct {
	isManager        bool
	workers          int
	runningRuns      int
	queuedRuns       int
	pendingProposals int
}

// deriveSessionHosts returns the manager host and the map of all active hosts referenced by
// sessionID (manager host, live workers, non-terminal linked workflow runs, and pending linked
// proposals' target hosts), read through the viewer's RLS-enforced pool.
func deriveSessionHosts(ctx context.Context, p *pgxpool.Pool, sessionID string) (string, map[string]*sessionHostCounts, error) {
	var managerHost string
	err := p.QueryRow(ctx, `
		SELECT coalesce(nullif(m.host, ''), s.host)
		FROM grimm_sessions s
		LEFT JOIN LATERAL (
			SELECT host FROM grimm_managers WHERE session_id = s.id ORDER BY epoch DESC LIMIT 1
		) m ON true
		WHERE s.id = $1`, sessionID).Scan(&managerHost)
	if err != nil {
		return "", nil, err
	}

	counts := map[string]*sessionHostCounts{}
	get := func(h string) *sessionHostCounts {
		c := counts[h]
		if c == nil {
			c = &sessionHostCounts{}
			counts[h] = c
		}
		return c
	}
	if managerHost != "" {
		get(managerHost).isManager = true
	}

	// Live workers' hosts.
	rows, err := p.Query(ctx, `
		SELECT w.host, count(*)::int
		FROM grimm_workers w
		WHERE w.session_id = $1
		  AND w.status IN ('starting', 'running', 'idle')
		  AND w.host <> ''
		GROUP BY w.host`, sessionID)
	if err != nil {
		return "", nil, err
	}
	for rows.Next() {
		var h string
		var n int
		if err := rows.Scan(&h, &n); err != nil {
			rows.Close()
			return "", nil, err
		}
		get(h).workers = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}

	// Active linked workflow runs' hosts.
	rows, err = p.Query(ctx, `
		SELECT r.host,
		       count(*) FILTER (WHERE r.status IN ('finding_project', 'starting', 'running', 'stalled'))::int,
		       count(*) FILTER (WHERE r.status = 'queued' OR r.start_retry_queued)::int
		FROM grimm_workflow_runs g
		JOIN workflow_proposals p ON p.id = g.proposal_id
		JOIN workflow_runs r ON r.id = p.started_run_id
		WHERE g.session_id = $1
		  AND r.host <> ''
		  AND r.status NOT IN ('succeeded', 'failed', 'canceled')
		GROUP BY r.host`, sessionID)
	if err != nil {
		return "", nil, err
	}
	for rows.Next() {
		var h string
		var running, queued int
		if err := rows.Scan(&h, &running, &queued); err != nil {
			rows.Close()
			return "", nil, err
		}
		c := get(h)
		c.runningRuns = running
		c.queuedRuns = queued
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}

	// Pending linked proposals' target hosts.
	rows, err = p.Query(ctx, `
		SELECT coalesce(nullif(p.host, ''), p.before_state->'definition'->>'host', '') AS host,
		       count(*)::int
		FROM grimm_workflow_runs g
		JOIN workflow_proposal_status p ON p.id = g.proposal_id
		WHERE g.session_id = $1
		  AND p.effective_status = 'pending'
		  AND coalesce(nullif(p.host, ''), p.before_state->'definition'->>'host', '') <> ''
		GROUP BY 1`, sessionID)
	if err != nil {
		return "", nil, err
	}
	for rows.Next() {
		var h string
		var n int
		if err := rows.Scan(&h, &n); err != nil {
			rows.Close()
			return "", nil, err
		}
		get(h).pendingProposals = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}

	return managerHost, counts, nil
}

func loadHostSummaries(ctx context.Context, p *pgxpool.Pool, hostNames []string, counts map[string]*sessionHostCounts, limits workflow.Limits) ([]grimmHostSummary, error) {
	if len(hostNames) == 0 {
		return []grimmHostSummary{}, nil
	}
	rows, err := p.Query(ctx, `
		SELECT u.host,
		       coalesce(hs.online, false) AS online,
		       coalesce(hs.available, false) AS available,
		       coalesce(hs.availability, 'offline') AS availability,
		       coalesce(hs.intermittent, false) AS intermittent,
		       (c.minute IS NOT NULL) AS has_reading,
		       coalesce(c.fresh, false) AS fresh,
		       c.minute,
		       coalesce(c.cpus, 0)::int AS cpus,
		       c.cpu_avg_pct::double precision,
		       c.cpu_max_pct::double precision,
		       CASE WHEN c.minute IS NOT NULL THEN c.load1::double precision END,
		       CASE WHEN c.minute IS NOT NULL THEN c.load5::double precision END,
		       CASE WHEN c.minute IS NOT NULL THEN c.load15::double precision END,
		       c.load1_per_cpu::double precision,
		       coalesce(c.mem_total, 0)::bigint,
		       coalesce(c.mem_available_min, 0)::bigint,
		       CASE WHEN c.mem_used_frac IS NOT NULL THEN c.mem_used_frac * 100.0 END,
		       CASE WHEN c.disk_used_frac IS NOT NULL THEN c.disk_used_frac * 100.0 END,
		       c.psi_cpu_some::double precision,
		       c.psi_mem_some::double precision,
		       c.psi_io_some::double precision,
		       coalesce(c.oom_kills, 0)::int,
		       coalesce(hs.running_agents, 0)::int,
		       coalesce(wr.running_runs, 0)::int,
		       coalesce(wr.waiting_runs, 0)::int,
		       coalesce(wq.queued_runs, 0)::int,
		       coalesce(wq.queue_head_reason, '')
		FROM unnest($1::text[]) AS u(host)
		LEFT JOIN host_status hs ON hs.name = u.host
		LEFT JOIN host_current c ON c.host = u.host
		LEFT JOIN LATERAL (
			SELECT count(*) FILTER (WHERE r.status IN ('finding_project', 'starting', 'running', 'stalled')) AS running_runs,
			       count(*) FILTER (WHERE r.status = 'waiting') AS waiting_runs
			FROM workflow_runs r
			WHERE r.host = u.host
		) wr ON true
		LEFT JOIN LATERAL (
			SELECT count(*) AS queued_runs,
			       coalesce((SELECT q2.queue_reason FROM workflow_run_queue q2 WHERE q2.host = u.host AND q2.position = 1 LIMIT 1), '') AS queue_head_reason
			FROM workflow_run_queue q
			WHERE q.host = u.host
		) wq ON true`, hostNames)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]grimmHostSummary, 0, len(hostNames))
	for rows.Next() {
		var s grimmHostSummary
		if err := rows.Scan(
			&s.Host,
			&s.Online,
			&s.Available,
			&s.Availability,
			&s.Intermittent,
			&s.HasReading,
			&s.Fresh,
			&s.Minute,
			&s.CPUs,
			&s.CPUAvgPct,
			&s.CPUMaxPct,
			&s.Load1,
			&s.Load5,
			&s.Load15,
			&s.Load1PerCPU,
			&s.MemTotal,
			&s.MemAvailableMin,
			&s.MemUsedPct,
			&s.DiskUsedPct,
			&s.PSICPUSome,
			&s.PSIMemSome,
			&s.PSIIOSome,
			&s.OOMKillsMinute,
			&s.RunningAgents,
			&s.RunningRuns,
			&s.WaitingRuns,
			&s.QueuedRuns,
			&s.QueueHeadReason,
		); err != nil {
			return nil, err
		}
		if sc := counts[s.Host]; sc != nil {
			s.IsManager = sc.isManager
			s.SessionWorkers = sc.workers
			s.SessionRunningRuns = sc.runningRuns
			s.SessionQueuedRuns = sc.queuedRuns
			s.SessionPendingProposals = sc.pendingProposals
		}
		s.AdmissionState, s.AdmissionFlags = computeHostAdmission(s, limits)
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b grimmHostSummary) int {
		if a.IsManager != b.IsManager {
			if a.IsManager {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.QueuedRuns, a.QueuedRuns); c != 0 {
			return c
		}
		if c := cmp.Compare(b.SessionRunningRuns+b.SessionWorkers, a.SessionRunningRuns+a.SessionWorkers); c != 0 {
			return c
		}
		return cmp.Compare(a.Host, b.Host)
	})
	return out, nil
}

func loadGrimmSessionHosts(ctx context.Context, p *pgxpool.Pool, sessionID string, limits workflow.Limits) (*grimmHostsPayload, error) {
	managerHost, counts, err := deriveSessionHosts(ctx, p, sessionID)
	if err != nil {
		return nil, err
	}
	return grimmHostsPayloadFor(ctx, p, managerHost, counts, limits)
}

// grimmHostsPayloadFor builds the hosts payload from an already derived set of session hosts.
func grimmHostsPayloadFor(ctx context.Context, p *pgxpool.Pool, managerHost string, counts map[string]*sessionHostCounts, limits workflow.Limits) (*grimmHostsPayload, error) {
	hostNames := make([]string, 0, len(counts))
	for h := range counts {
		hostNames = append(hostNames, h)
	}
	summaries, err := loadHostSummaries(ctx, p, hostNames, counts, limits)
	if err != nil {
		return nil, err
	}
	return &grimmHostsPayload{
		ManagerHost: managerHost,
		Limits:      toGrimmHostLimits(limits),
		Hosts:       summaries,
	}, nil
}

// grimmHostsList is GET /api/grimm/sessions/{id}/hosts.
func (a *app) grimmHostsList(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !grimm.ValidID(id) {
			http.NotFound(w, r)
			return
		}
		payload, err := loadGrimmSessionHosts(r.Context(), v.pool, id, a.workflowLimits())
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSON(w, payload)
	}
}

// grimmHostDetailHandler is GET /api/grimm/sessions/{id}/hosts/{host}: lazy detail for one host.
func (a *app) grimmHostDetailHandler(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id, host := r.PathValue("id"), r.PathValue("host")
		if !grimm.ValidID(id) || host == "" {
			http.NotFound(w, r)
			return
		}
		_, counts, err := deriveSessionHosts(ctx, v.pool, id)
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			grimmError(w, err)
			return
		}
		// If the host is not currently in the session's active set, allow it only if it belongs
		// to the viewer's account (RLS on host_status); otherwise 404.
		if counts[host] == nil {
			var exists bool
			if err := v.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_status WHERE name = $1)`, host).Scan(&exists); err != nil {
				grimmError(w, err)
				return
			}
			if !exists {
				http.NotFound(w, r)
				return
			}
		}

		limits := a.workflowLimits()
		summaries, err := loadHostSummaries(ctx, v.pool, []string{host}, counts, limits)
		if err != nil {
			grimmError(w, err)
			return
		}
		if len(summaries) == 0 {
			http.NotFound(w, r)
			return
		}
		summary := summaries[0]

		// Filesystems
		fsRows, err := v.pool.Query(ctx, `
			SELECT mount, device, fs_type, total, available, used_frac
			FROM host_filesystems
			WHERE host = $1
			ORDER BY used_frac DESC NULLS LAST, mount`, host)
		if err != nil {
			grimmError(w, err)
			return
		}
		filesystems := []grimmHostFilesystem{}
		for fsRows.Next() {
			var f grimmHostFilesystem
			if err := fsRows.Scan(&f.Mount, &f.Device, &f.FSType, &f.Total, &f.Available, &f.UsedFrac); err != nil {
				fsRows.Close()
				grimmError(w, err)
				return
			}
			filesystems = append(filesystems, f)
		}
		fsRows.Close()
		if err := fsRows.Err(); err != nil {
			grimmError(w, err)
			return
		}

		// Recent OOMs (last 24h, limit 8)
		oomRows, err := v.pool.Query(ctx, `
			SELECT at, pid, comm, agent_id, anon_rss
			FROM oom_kills
			WHERE host = $1 AND at > now() - interval '24 hours'
			ORDER BY at DESC
			LIMIT 8`, host)
		if err != nil {
			grimmError(w, err)
			return
		}
		recentOOMs := []grimmHostOOM{}
		for oomRows.Next() {
			var o grimmHostOOM
			if err := oomRows.Scan(&o.At, &o.PID, &o.Comm, &o.AgentID, &o.AnonRSS); err != nil {
				oomRows.Close()
				grimmError(w, err)
				return
			}
			recentOOMs = append(recentOOMs, o)
		}
		oomRows.Close()
		if err := oomRows.Err(); err != nil {
			grimmError(w, err)
			return
		}

		// Top 8 session agents on this host over the last 15m
		agRows, err := v.pool.Query(ctx, `
			SELECT ga.name,
			       ga.role,
			       ga.agent_id,
			       max(am.mem_max)::bigint,
			       coalesce(sum(am.cpu_seconds), 0)::double precision,
			       max(am.processes_max)::int,
			       max(am.minute)
			FROM grimm_agents ga
			JOIN agent_minutes am
			  ON am.host = ga.host
			 AND am.agent_id = ga.agent_id
			 AND am.minute >= coalesce($3::timestamptz, now()) - interval '15 minutes'
			WHERE ga.session_id = $1
			  AND ga.host = $2
			GROUP BY ga.name, ga.role, ga.agent_id
			ORDER BY max(am.mem_max) DESC, coalesce(sum(am.cpu_seconds), 0) DESC, ga.name
			LIMIT 8`, id, host, summary.Minute)
		if err != nil {
			grimmError(w, err)
			return
		}
		sessionAgents := []grimmHostSessionAgent{}
		for agRows.Next() {
			var ag grimmHostSessionAgent
			if err := agRows.Scan(&ag.Name, &ag.Role, &ag.AgentID, &ag.MemMax, &ag.CPUSeconds, &ag.ProcessesMax, &ag.LastMinute); err != nil {
				agRows.Close()
				grimmError(w, err)
				return
			}
			sessionAgents = append(sessionAgents, ag)
		}
		agRows.Close()
		if err := agRows.Err(); err != nil {
			grimmError(w, err)
			return
		}

		// Top 5 queued runs on this host
		qRows, err := v.pool.Query(ctx, `
			SELECT q.run_id::text,
			       q.position::int,
			       coalesce(q.title, ''),
			       coalesce(q.queue_reason, ''),
			       EXISTS (
			           SELECT 1
			           FROM grimm_workflow_runs g
			           JOIN workflow_proposals p ON p.id = g.proposal_id
			           WHERE g.session_id = $2 AND p.started_run_id = q.run_id
			       ) AS is_session_run
			FROM workflow_run_queue q
			WHERE q.host = $1
			ORDER BY q.position
			LIMIT 5`, host, id)
		if err != nil {
			grimmError(w, err)
			return
		}
		queuedList := []grimmHostQueuedRun{}
		for qRows.Next() {
			var qr grimmHostQueuedRun
			if err := qRows.Scan(&qr.RunID, &qr.Position, &qr.Title, &qr.QueueReason, &qr.IsSessionRun); err != nil {
				qRows.Close()
				grimmError(w, err)
				return
			}
			queuedList = append(queuedList, qr)
		}
		qRows.Close()
		if err := qRows.Err(); err != nil {
			grimmError(w, err)
			return
		}

		writeJSON(w, grimmHostDetail{
			grimmHostSummary: summary,
			Limits:           toGrimmHostLimits(limits),
			Filesystems:      filesystems,
			RecentOOMs:       recentOOMs,
			SessionAgents:    sessionAgents,
			QueuedList:       queuedList,
		})
	}
}

// grimmFollowHostResources keeps subs synchronized with fleet.HostResourcesTopic for every host
// in counts (the session's derived active set), unsubscribing hosts that have left it.
func (a *app) grimmFollowHostResources(ctx context.Context, counts map[string]*sessionHostCounts, subs map[string]func(), out chan struct{}) {
	for h := range counts {
		if subs[h] != nil {
			continue
		}
		ch, stop := a.changes.Subscribe(fleet.HostResourcesTopic(h))
		done := make(chan struct{})
		go relay(ctx, done, ch, out)
		subs[h] = func() { close(done); stop() }
	}
	for h, stop := range subs {
		if counts[h] == nil {
			stop()
			delete(subs, h)
		}
	}
}

// grimmSendHosts reads the resources of the session's derived active hosts through the viewer's
// RLS-enforced pool and pushes a deduplicated `hosts` SSE event whenever anything changed.
func grimmSendHosts(ctx context.Context, p *pgxpool.Pool, w http.ResponseWriter, flusher http.Flusher, managerHost string, counts map[string]*sessionHostCounts, limits workflow.Limits, last *string) error {
	payload, err := grimmHostsPayloadFor(ctx, p, managerHost, counts, limits)
	if err != nil {
		return err
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if string(b) == *last {
		return nil
	}
	*last = string(b)
	return writeSSE(w, flusher, "hosts", "", json.RawMessage(b))
}
