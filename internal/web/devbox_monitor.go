package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The Devboxes section of /hosts: each pending burst devbox proposal, to approve or deny, and each
// active burst devbox and each one from the last 24 hours, live. Everything it shows is readable
// with SQL (devbox_proposal_status, devbox_status, devbox_instance_events, workflow_runs,
// workflow_run_host_moves); these routes gather it for the page and push it as it changes.

// devboxesPayload is GET /api/devboxes and the stream's `devboxes` event.
type devboxesPayload struct {
	// Configured: this server provisions devboxes (else the section shows only past boxes).
	Configured bool `json:"configured"`
	// MonthSpentUSD is the account's devbox spend this UTC month; MonthBudgetUSD its limit
	// (its owner's in Settings, else the server's; 0 when the server provisions no devboxes).
	MonthSpentUSD  float64 `json:"month_spent_usd"`
	MonthBudgetUSD float64 `json:"month_budget_usd"`
	// Proposals are the account's pending proposals, newest first: only the signed-in human
	// approves or denies one (POST /api/devbox/proposals/{id}/approve or /deny).
	Proposals []devboxProposalView `json:"proposals"`
	Boxes     []devboxView         `json:"boxes"`
	// ProposeDefaults fills the propose form; nil when the server proposes no devboxes.
	ProposeDefaults *devboxProposeDefaults `json:"propose_defaults,omitempty"`
}

// devboxProposalView is a devbox_proposal_status row; spec_json decodes to the quoted Spec.
type devboxProposalView struct {
	ID              string            `json:"id"`
	Provider        string            `json:"provider"`
	Spec            devbox.Spec       `json:"spec_json"`
	HourlyUSD       float64           `json:"hourly_usd"`
	EstHours        float64           `json:"est_hours"`
	EstTotalUSD     float64           `json:"est_total_usd"`
	IdleTimeoutMin  int               `json:"idle_timeout_min"`
	HardLifetimeMin int               `json:"hard_lifetime_min"`
	SpendCapUSD     float64           `json:"spend_cap_usd"`
	TriggerReason   string            `json:"trigger_reason"`
	Repos           []devbox.RepoSpec `json:"repos"`
	CreatedAt       string            `json:"created_at"`
	ExpiresAt       string            `json:"expires_at"`
}

// devboxProposalsQuery reads the account's pending (and unexpired) proposals, newest first.
const devboxProposalsQuery = `SELECT coalesce(jsonb_agg(to_jsonb(p) ORDER BY p.created_at DESC), '[]'::jsonb)
FROM devbox_proposal_status p WHERE p.effective_status = 'pending'`

// devboxView is one devbox_status row with its history and the runs on it.
type devboxView struct {
	ID                 string                      `json:"id"`
	HostName           string                      `json:"host_name"`
	Provider           string                      `json:"provider"`
	HourlyUSD          float64                     `json:"hourly_usd"`
	State              string                      `json:"state"`
	Step               string                      `json:"step"`
	StepAt             *string                     `json:"step_at"`
	CreatedAt          string                      `json:"created_at"`
	ReadyAt            *string                     `json:"ready_at"`
	LastActiveAt       *string                     `json:"last_active_at"`
	IdleSince          *string                     `json:"idle_since"`
	IdleTimeoutMin     int                         `json:"idle_timeout_min"`
	HardExpiresAt      string                      `json:"hard_expires_at"`
	EndRequestedAt     *string                     `json:"end_requested_at"`  // when its owner ended it
	OrderAgainUntil    *string                     `json:"order_again_until"` // nobody would sell it: until when it is ordered again by itself
	SpendCapUSD        float64                     `json:"spend_cap_usd"`
	AccruedUSD         float64                     `json:"accrued_usd"`
	HardCapWarnedAt    *string                     `json:"hard_cap_warned_at"`
	WipingStartedAt    *string                     `json:"wiping_started_at"`
	WipeMethod         string                      `json:"wipe_method"`
	WipeVerifiedAt     *string                     `json:"wipe_verified_at"`
	DeletedAt          *string                     `json:"deleted_at"`
	DeleteReason       string                      `json:"delete_reason"`
	LastError          string                      `json:"last_error"`
	Active             bool                        `json:"active"`
	Online             bool                        `json:"online"`
	Availability       string                      `json:"availability"`
	HostDraining       bool                        `json:"host_draining"`
	Agents             int                         `json:"agents"`
	RunningAgents      int                         `json:"running_agents"`
	Minute             *string                     `json:"minute"`
	CPUs               int                         `json:"cpus"`
	CPUAvgPct          *float64                    `json:"cpu_avg_pct"`
	Load1              *float64                    `json:"load1"`
	MemTotal           int64                       `json:"mem_total"`
	MemUsedPct         *float64                    `json:"mem_used_pct"`
	ActiveRuns         int                         `json:"active_runs"`
	BurstMoves         int                         `json:"burst_moves"`
	Repos              []devbox.RepoSpec           `json:"repos"`
	ReportedRepos      []string                    `json:"reported_repos"`
	SSHHostKey         string                      `json:"ssh_host_key"`
	SSHFingerprint     string                      `json:"ssh_fingerprint"`
	ReadinessJSON      *hostclient.ReadinessReport `json:"readiness_json"`
	ReadinessCheckedAt *string                     `json:"readiness_checked_at"`
	// Events is the box's history, oldest first (the newest 60).
	Events []devboxEventView `json:"events"`
	// Runs are its active workflow runs; BurstRuns the queued runs burst-moved onto it.
	Runs      []devboxRunView `json:"runs"`
	BurstRuns []devboxRunView `json:"burst_runs"`
}

type devboxEventView struct {
	At     string `json:"at"`
	State  string `json:"state"`
	Step   string `json:"step"`
	Detail string `json:"detail"`
	Error  string `json:"error"`
}

type devboxRunView struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	// FromHost is where a burst-moved run was queued before.
	FromHost string `json:"from_host,omitempty"`
}

// devboxesQuery reads the account's active devboxes and those from the last 24 hours, newest
// first, through the viewer's read-only pool (row-level security keeps it to the account).
const devboxesQuery = `SELECT coalesce(jsonb_agg(b ORDER BY (b->>'active')::boolean DESC, b->>'created_at' DESC), '[]'::jsonb)
FROM (
	SELECT to_jsonb(s) || jsonb_build_object(
		'end_requested_at', (SELECT i.end_requested_at FROM devbox_instances i WHERE i.id = s.id),
		'order_again_until', (` + devbox.OrderAgainUntilSQL + `),
		'events', coalesce((SELECT jsonb_agg(jsonb_build_object('at', e.at, 'state', e.state, 'step', e.step,
				'detail', left(e.detail, 500), 'error', e.error) ORDER BY e.id)
			FROM (SELECT * FROM devbox_instance_events e WHERE e.instance_id = s.id ORDER BY e.id DESC LIMIT 60) e), '[]'::jsonb),
		'runs', coalesce((SELECT jsonb_agg(jsonb_build_object('id', r.id, 'title', r.title, 'status', r.status) ORDER BY r.created_at)
			FROM workflow_runs r
			WHERE r.host = s.host_name AND r.status IN ('queued', 'finding_project', 'starting', 'running', 'waiting', 'parked_signoff', 'stalled')), '[]'::jsonb),
		'burst_runs', coalesce((SELECT jsonb_agg(jsonb_build_object('id', r.id, 'title', r.title, 'status', r.status,
				'from_host', mv.from_host) ORDER BY mv.at)
			FROM workflow_run_host_moves mv JOIN workflow_runs r ON r.id = mv.run_id
			WHERE mv.to_host = s.host_name AND mv.kind = 'burst'), '[]'::jsonb)) AS b
	FROM devbox_status s
	WHERE s.active OR s.created_at > now() - interval '24 hours' OR s.deleted_at > now() - interval '24 hours'
	ORDER BY s.active DESC, s.created_at DESC
	LIMIT 30
) x`

func (a *app) devboxesPayload(ctx context.Context, p *pgxpool.Pool, accountID int64) (devboxesPayload, error) {
	out := devboxesPayload{Configured: a.devboxRec != nil, Proposals: []devboxProposalView{}, Boxes: []devboxView{}}
	var raw []byte
	if err := p.QueryRow(ctx, devboxProposalsQuery).Scan(&raw); err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out.Proposals); err != nil {
		return out, err
	}
	if err := p.QueryRow(ctx, devboxesQuery).Scan(&raw); err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out.Boxes); err != nil {
		return out, err
	}
	if a.devboxRec != nil {
		limits, err := a.devboxRec.SpendLimits(ctx, accountID)
		if err != nil {
			return out, err
		}
		out.MonthBudgetUSD = limits.MonthlyUSD
	}
	if a.devboxDet != nil {
		d, err := a.devboxDet.ProposeDefaults(ctx, accountID)
		if err != nil {
			return out, err
		}
		out.ProposeDefaults = proposeDefaultsView(d)
	}
	monthStart := time.Now().UTC()
	monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	if err := p.QueryRow(ctx, `SELECT coalesce(sum(accrued_usd), 0)::double precision FROM devbox_instances
		WHERE created_at >= $1 AND created_at < $2`, monthStart, monthStart.AddDate(0, 1, 0)).Scan(&out.MonthSpentUSD); err != nil {
		return out, err
	}
	return out, nil
}

// devboxesGet is GET /api/devboxes.
func (a *app) devboxesGet(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := a.devboxesPayload(r.Context(), v.pool, v.acct.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, p)
	}
}

// devboxesStream is GET /api/devboxes/stream: `event: devboxes` with the same payload as
// GET /api/devboxes, first at once and then whenever it changes. It wakes on the account's devbox
// topic (every state change, step and hourly accrual, from the devbox_instances trigger), on each
// active box's resource report, and every 15 seconds (a keepalive, and a re-read that catches
// runs starting and ending); it sends only when the payload differs from the last one sent.
func (a *app) devboxesStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		// Subscribe before the first read, so no change between it and the wait is missed.
		devboxWake, stopDevbox := a.changes.Subscribe(fleet.DevboxTopic(v.acct.ID))
		defer stopDevbox()
		hostRes := make(chan struct{}, 1)
		hostSubs := map[string]func(){}
		defer func() {
			for _, stop := range hostSubs {
				stop()
			}
		}()
		follow := func(p devboxesPayload) {
			active := map[string]bool{}
			for _, b := range p.Boxes {
				if b.Active {
					active[b.HostName] = true
				}
			}
			for h := range active {
				if hostSubs[h] != nil {
					continue
				}
				ch, stop := a.changes.Subscribe(fleet.HostResourcesTopic(h))
				done := make(chan struct{})
				go relay(ctx, done, ch, hostRes)
				hostSubs[h] = func() { close(done); stop() }
			}
			for h, stop := range hostSubs {
				if !active[h] {
					stop()
					delete(hostSubs, h)
				}
			}
		}
		var last string
		send := func() error {
			p, err := a.devboxesPayload(ctx, v.pool, v.acct.ID)
			if err != nil {
				return err
			}
			follow(p)
			b, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if string(b) == last {
				return nil
			}
			last = string(b)
			return writeSSE(w, flusher, "devboxes", "", json.RawMessage(b))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		if err := send(); err != nil {
			return
		}
		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-devboxWake:
			case <-hostRes:
			case <-keepalive.C:
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
			if err := send(); err != nil {
				return
			}
		}
	}
}

// relay passes each signal from from on to to (dropping it when to is full) until done or ctx ends.
func relay(ctx context.Context, done <-chan struct{}, from <-chan struct{}, to chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-from:
			select {
			case to <- struct{}{}:
			default:
			}
		}
	}
}
