// Package fleet stores each host's latest report in Postgres as hosts > workspaces > agents.
package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Host is a host as the server last heard from it, with its workspaces and their agents.
// Report.Paseo carries the daemon's status; its Workspaces and Agents are empty here.
type Host struct {
	Report   hostclient.Report `json:"report"`
	LastSeen time.Time         `json:"lastSeen"` // when the server last heard from it
	Online   bool              `json:"online"`   // it holds a stream to the server
	// Intermittent: it comes and goes (a laptop). Availability is host_status.availability:
	// available, returning, away (an intermittent host with no stream) or offline.
	Intermittent bool   `json:"intermittent"`
	Availability string `json:"availability"`
	// Ephemeral: an on-demand burst devbox, torn down automatically; Draining: it takes no new
	// work while what it runs finishes, ahead of teardown (hosts.ephemeral, hosts.draining).
	Ephemeral bool `json:"ephemeral"`
	Draining  bool `json:"draining"`
	// Archived: an old host put away (hosts.archived_at, since ArchivedAt): it takes no new work and
	// pages leave it out of the live fleet; it keeps its key and history (SetArchived).
	Archived          bool               `json:"archived"`
	ArchivedAt        *time.Time         `json:"archivedAt,omitempty"`
	CapacityDiskFree  *int64             `json:"capacityDiskFree,omitempty"`
	CapacityAt        *time.Time         `json:"capacityAt,omitempty"`
	AdmissionOverride *AdmissionOverride `json:"admissionOverride,omitempty"`
	Workspaces        []WorkspaceAgents  `json:"workspaces"`
}

type WorkspaceAgents struct {
	hostclient.Workspace
	Listed bool        `json:"listed"` // false: Paseo did not list it, but an agent is in it
	Agents []AgentView `json:"agents"`
}

// AgentView is an agent and how much of its transcript is synced.
type AgentView struct {
	PermissionStuck bool `json:"permissionStuck"`
	hostclient.Agent
	TranscriptSynced  bool               `json:"transcriptSynced"`
	TranscriptEntries int                `json:"transcriptEntries"` // 0 from ListWithoutEntryCounts
	Archived          bool               `json:"archived"`
	Container         *RunContainerAgent `json:"-"` // what is known of a run container's agent (Registry.RunContainerAgent); nil for the host's own
}

type Registry struct{ p *pgxpool.Pool }

// New returns the registry on p, which must be migrated (db.Migrate).
func New(p *pgxpool.Pool) *Registry { return &Registry{p: p} }

// Record stores rep, received at at, as its host's latest state. Each report is
// complete, but only new, changed and missing workspaces and agents need writes.
func (r *Registry) Record(ctx context.Context, rep hostclient.Report, at time.Time) error {
	return r.record(ctx, rep, at, "")
}

// RecordStream accepts reports only from the current stream. The host row lock
// keeps a replacement from inheriting a report's retry capability. It is FOR NO KEY UPDATE, which
// lets others insert rows that reference the host (a command, a model wait) during a long report.
func (r *Registry) RecordStream(ctx context.Context, rep hostclient.Report, at time.Time, stream string) error {
	return r.record(ctx, rep, at, stream)
}

func (r *Registry) record(ctx context.Context, rep hostclient.Report, at time.Time, stream string) error {
	ps := rep.Paseo
	providers, err := json.Marshal(nonNil(ps.Providers))
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		if stream != "" {
			var prevScopedRemove bool
			err := tx.QueryRow(ctx, "SELECT scoped_remove FROM hosts WHERE name = $1 AND stream_id = $2 FOR NO KEY UPDATE",
				rep.Name, stream).Scan(&prevScopedRemove)
			if errors.Is(err, pgx.ErrNoRows) {
				return errors.New("host stream was replaced")
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE hosts SET start_retry_keys = $3, scoped_remove = $4, bot_lanes = $5, bot_keep_files = $6, run_handovers = $7, bot_sessions = $8, run_transcripts_since = CASE WHEN $9 THEN coalesce(run_transcripts_since, $10) END WHERE name = $1 AND stream_id = $2",
				rep.Name, stream, rep.StartRetryKeys, rep.ScopedRemove, rep.BotLanes, rep.BotKeepFiles, rep.RunHandovers, rep.BotSessions, rep.RunTranscripts, at); err != nil {
				return err
			}
			// Only wake legacy-refused cleanups when ScopedRemove transitions to true on this
			// stream; periodic host reports must never cancel transient retry backoff.
			if rep.ScopedRemove && !prevScopedRemove {
				if _, err := tx.Exec(ctx, `UPDATE run_container_cleanups
					SET status = 'pending',
						command_id = NULL,
						attempts = CASE WHEN status = 'failed' THEN 0 ELSE attempts END,
						next_attempt_at = $2,
						updated_at = $2,
						completed_at = NULL
					WHERE host = $1
					  AND last_error ILIKE '%unknown field%'
					  AND ((status = 'pending' AND next_attempt_at > $2) OR status = 'failed')`,
					rep.Name, at); err != nil {
					return err
				}
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO hosts (name, client_version, collected_at, last_seen, connected, paseo_error,
			status_error, paseo_version, hostname, listen, pid, started_at, providers, providers_at, disconnected_since)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, CASE WHEN $5 THEN NULL ELSE $4::timestamptz END)
			ON CONFLICT (name) DO UPDATE SET client_version = EXCLUDED.client_version, collected_at = EXCLUDED.collected_at,
			last_seen = EXCLUDED.last_seen, connected = EXCLUDED.connected, paseo_error = EXCLUDED.paseo_error,
			disconnected_since = CASE WHEN EXCLUDED.connected THEN NULL ELSE coalesce(hosts.disconnected_since, EXCLUDED.disconnected_since) END,
			status_error = EXCLUDED.status_error, paseo_version = EXCLUDED.paseo_version, hostname = EXCLUDED.hostname,
			listen = EXCLUDED.listen, pid = EXCLUDED.pid, started_at = EXCLUDED.started_at,
			providers = CASE WHEN EXCLUDED.connected AND (EXCLUDED.providers_at IS NOT NULL OR jsonb_array_length(EXCLUDED.providers) > 0) THEN EXCLUDED.providers ELSE hosts.providers END,
			providers_at = CASE WHEN EXCLUDED.connected AND EXCLUDED.providers_at IS NOT NULL THEN EXCLUDED.providers_at ELSE hosts.providers_at END`,
			rep.Name, rep.Version, nullTime(rep.CollectedAt), at, ps.Connected, ps.Error, ps.StatusError, ps.Version,
			ps.Hostname, ps.Listen, ps.PID, nullTime(ps.StartedAt), providers, nullTime(ps.ProvidersAt))
		if err != nil {
			return err
		}
		if err := CaptureWorkflowAgents(ctx, tx, rep.Name, "", at); err != nil {
			return err
		}
		projects, err := json.Marshal(nonNil(ps.Projects))
		if err != nil {
			return err
		}
		// A report without its daemon lists no projects because it cannot, not because the host
		// has none: it keeps the last, as providers do, so host_repositories does not read empty
		// while the link reconnects (a dependent run released then failed start-time validation).
		if _, err := tx.Exec(ctx, "UPDATE hosts SET projects = CASE WHEN $4 THEN $2 ELSE projects END, report_received_at = $3 WHERE name = $1",
			rep.Name, projects, at, ps.Connected); err != nil {
			return err
		}
		if rep.Identity != nil {
			if _, err := tx.Exec(ctx, `UPDATE hosts SET
				ssh_public_key = CASE WHEN $2 <> '' THEN $2 ELSE ssh_public_key END,
				ssh_host_key = CASE WHEN $3 <> '' THEN $3 ELSE ssh_host_key END,
				ssh_fingerprint = CASE WHEN $4 <> '' THEN $4 ELSE ssh_fingerprint END,
				tailscale_ip = CASE WHEN $5 <> '' THEN $5 ELSE tailscale_ip END
				WHERE name = $1`,
				rep.Name, rep.Identity.SSHPublicKey, rep.Identity.SSHHostKey, rep.Identity.SSHFingerprint, rep.Identity.TailscaleIP); err != nil {
				return err
			}
		}
		listed := map[string]bool{}
		var wrows [][]any
		for _, w := range ps.Workspaces {
			if w.ID == "" || listed[w.ID] {
				continue
			}
			listed[w.ID] = true
			wrows = append(wrows, []any{rep.Name, w.ID, true, w.Name, w.Kind, w.Status, w.Directory, w.Project, w.Branch, w.Dirty,
				w.Additions, w.Deletions, nullTime(w.CreatedAt), nullTime(w.ActivityAt), nullTime(w.LastUserMessageAt), w.ProjectRoot, nonNil(w.Tags)})
		}
		seen := map[string]bool{}
		var arows [][]any
		for _, a := range ps.Agents {
			if a.ID == "" || a.WorkspaceID == "" || seen[a.ID] {
				continue
			}
			seen[a.ID] = true
			if !listed[a.WorkspaceID] {
				listed[a.WorkspaceID] = true // keep the agent: its workspace is archived or in the background
				wrows = append(wrows, []any{rep.Name, a.WorkspaceID, false, "", "", "", a.Cwd, "", "", false, 0, 0, nil, nil, nil, "", []string{}})
			}
			arows = append(arows, []any{rep.Name, a.ID, a.WorkspaceID, a.ParentID, a.Title, a.Provider, a.Model, a.Thinking,
				a.Status, a.Cwd, a.RequiresAttention, a.AttentionReason, nullTime(a.CreatedAt), nullTime(a.UpdatedAt),
				nullTime(a.LastUserMessageAt), nullCount(a.ContextTokens), nullCount(a.ContextWindow), max(a.WaitingOn, 0)})
		}
		if err := keepBotAgents(ctx, tx, rep.Name, slices.Collect(maps.Keys(seen)), at); err != nil {
			return err
		}
		// Workspaces go in before the agents that move to them, and out after: removing one removes
		// the agents still in it.
		if err := mergeRows(ctx, tx, "workspaces", []string{"host", "id", "listed", "name", "kind", "status",
			"directory", "project", "branch", "dirty", "additions", "deletions", "created_at", "activity_at",
			"last_user_message_at", "project_root", "tags"}, wrows); err != nil {
			return err
		}
		if err := mergeRows(ctx, tx, "agents", []string{"host", "id", "workspace_id", "parent_id", "title",
			"provider", "model", "thinking", "status", "cwd", "requires_attention", "attention_reason", "created_at",
			"updated_at", "last_user_message_at", "context_tokens", "context_window", "waiting_on"}, arows); err != nil {
			return err
		}
		if err := removeMissing(ctx, tx, "agents", rep.Name, slices.Collect(maps.Keys(seen))); err != nil {
			return err
		}
		if err := removeMissing(ctx, tx, "workspaces", rep.Name, slices.Collect(maps.Keys(listed))); err != nil {
			return err
		}
		// Capture newly reported workers now so their resource samples reduce reservations immediately.
		if err := CaptureWorkflowAgents(ctx, tx, rep.Name, "", at); err != nil {
			return err
		}
		if !ps.Connected {
			// a host that lost its daemon keeps its transcripts and diffs until it can say what is gone
			_, err := tx.Exec(ctx, notifySQL, AgentsTopic(rep.Name))
			return err
		}
		// A connected daemon's complete agent list confirms archival. An outage leaves
		// these flags untouched; seeing an agent again clears its prior archived state.
		if _, err := tx.Exec(ctx, `UPDATE workflow_run_agents h SET archived=true
            WHERE h.host=$1 AND NOT h.archived
                AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.host=h.host AND a.id=h.agent_id)`, rep.Name); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_run_agents h SET archived=false FROM agents a
            WHERE a.host=$1 AND h.host=a.host AND h.agent_id=a.id AND h.archived`, rep.Name); err != nil {
			return err
		}
		if err := confirmBotAgents(ctx, tx, rep.Name); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM workspace_diffs d WHERE d.host = $1
			AND NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.host = d.host AND w.id = d.workspace_id AND w.listed)
            AND NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.host = d.host AND h.workspace_id = d.workspace_id)`, rep.Name); err != nil {
			return err
		}
		if err := removeArchivedChats(ctx, tx, rep.Name, at); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, notifySQL, AgentsTopic(rep.Name))
		return err
	})
}

// goneChats are the saved chats of host $1 to remove: a transcript stays with its agent while Paseo
// has it, and for good with a run's or a bot turn's. This reads the tables, not recorded_agents,
// which rebuilds every kept agent to say so: seconds on a host with thousands of captured agents,
// while the report held its runs.
const goneChats = `FROM transcripts t WHERE t.host = $1
	AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = t.host AND a.id = t.agent_id)
	AND NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.host = t.host AND h.agent_id = t.agent_id)
	AND NOT EXISTS (SELECT 1 FROM bot_turns b WHERE b.host = t.host AND b.agent_id = t.agent_id AND b.agent_id <> '')`

// removeArchivedChats deletes the saved chats of agents host no longer has, and audits how many. A
// host that has left its account (its stream outlives its key a moment) keeps them: nobody's log
// could say they went.
func removeArchivedChats(ctx context.Context, tx pgx.Tx, host string, at time.Time) error {
	var some bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 `+goneChats+`)`, host).Scan(&some); err != nil || !some {
		return err
	}
	account, err := hostAccountIDTx(ctx, tx, host)
	if err != nil || account == nil {
		return err
	}
	chats, err := tx.Exec(ctx, `DELETE `+goneChats, host)
	if err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: at, AccountID: account, Actor: audit.Actor{Kind: audit.ActorServer}, Action: "server_cleanup.remove_chats",
		ObjectType: "host", ObjectID: host,
		Summary:       map[string]any{"reason": "agents_archived_on_host"},
		DeletedCounts: map[string]int64{"transcripts": chats.RowsAffected()},
	})
}

// List returns every host by name. Its workspaces come with running agents first, then with any
// agents, then the most recently active; agents are running first, then newest.
func (r *Registry) List(ctx context.Context) ([]Host, error) {
	return r.list(ctx, listOptions{entryCounts: true})
}

// ListWithoutEntryCounts is List with every agent's TranscriptEntries left 0, for pages that do not
// show it: counting reads the whole fleet's transcript entries.
func (r *Registry) ListWithoutEntryCounts(ctx context.Context) ([]Host, error) {
	return r.list(ctx, listOptions{})
}

// Host is one host as ListWithoutEntryCounts has it, or nil when there is none of that name.
func (r *Registry) Host(ctx context.Context, host string) (*Host, error) {
	return r.scoped(ctx, listScope{host: host})
}

// Workspace is one workspace of a host with its agents, as ListWithoutEntryCounts has it, or nil
// when the host has none of that id. It reads that one workspace, not the fleet.
func (r *Registry) Workspace(ctx context.Context, host, id string) (*WorkspaceAgents, error) {
	h, err := r.scoped(ctx, listScope{host: host, workspace: id})
	if err != nil || h == nil || len(h.Workspaces) == 0 {
		return nil, err
	}
	return &h.Workspaces[0], nil
}

func (r *Registry) scoped(ctx context.Context, scope listScope) (*Host, error) {
	hosts, err := r.list(ctx, listOptions{scope: scope})
	if err != nil || len(hosts) == 0 {
		return nil, err
	}
	return &hosts[0], nil
}

// AgentWorkspace finds agent agentID on host, including a run's or a bot's archived agents, for transcript
// navigation (List, the live fleet, leaves them out, so they do not appear active or offer
// workspaces to reuse): the agent, its workspace (with all its agents, in List's order) and the
// workspace's other agents. It reads that one workspace, not the fleet. A host or agent it does not know is nil, nil.
func (r *Registry) AgentWorkspace(ctx context.Context, host, agentID string) (*AgentView, *WorkspaceAgents, []AgentView, error) {
	var workspaceID string
	err := r.p.QueryRow(ctx, "SELECT workspace_id FROM recorded_agents WHERE host = $1 AND id = $2 LIMIT 1", host, agentID).Scan(&workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	hosts, err := r.list(ctx, listOptions{history: true, entryCounts: true, scope: listScope{host: host, workspace: workspaceID}})
	if err != nil {
		return nil, nil, nil, err
	}
	for _, h := range hosts {
		for i := range h.Workspaces {
			ws := &h.Workspaces[i]
			for j := range ws.Agents {
				if ws.Agents[j].ID != agentID {
					continue
				}
				var siblings []AgentView
				for _, a := range ws.Agents {
					if a.ID != agentID {
						siblings = append(siblings, a)
					}
				}
				return &ws.Agents[j], ws, siblings, nil
			}
		}
	}
	return nil, nil, nil, nil
}

// listScope narrows list to one host and, within it, one workspace; empty fields do not narrow.
type listScope struct{ host, workspace string }

// where is the condition list adds for s on columns hostCol and workspaceCol (workspaceCol ""
// for a relation without one), with its arguments numbered from $1.
func (s listScope) where(hostCol, workspaceCol string) (string, []any) {
	var conds []string
	var args []any
	if s.host != "" {
		args = append(args, s.host)
		conds = append(conds, fmt.Sprintf("%s = $%d", hostCol, len(args)))
	}
	if s.workspace != "" && workspaceCol != "" {
		args = append(args, s.workspace)
		conds = append(conds, fmt.Sprintf("%s = $%d", workspaceCol, len(args)))
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// listOptions is what list reads: history adds recorded agents and workspaces to the live ones,
// and entryCounts counts each agent's transcript entries.
type listOptions struct {
	history, entryCounts bool
	scope                listScope
}

func (r *Registry) list(ctx context.Context, opts listOptions) ([]Host, error) {
	scope := opts.scope
	disabled, err := DisabledProviders(ctx, r.p)
	if err != nil {
		return nil, err
	}
	agentTable, workspaceTable := "agents", "workspace_status"
	if opts.history {
		agentTable, workspaceTable = "recorded_agents", "recorded_workspace_status"
	}
	entryCount := "0"
	if opts.entryCounts {
		entryCount = "(SELECT count(*) FROM transcript_entries e WHERE e.host = a.host AND e.agent_id = a.id)::int"
	}
	hostWhere, hostArgs := scope.where("hs.name", "")
	rows, err := r.p.Query(ctx, `SELECT hs.name, hs.client_version, hs.collected_at, hs.last_seen, hs.online, hs.connected, hs.paseo_error,
		hs.status_error, hs.paseo_version, hs.hostname, hs.listen, hs.pid, hs.started_at, hs.providers, hs.providers_at,
		h.projects, h.start_retry_keys,
		CASE WHEN coalesce(h.disk_total, 0) > 0 AND h.capacity_at IS NOT NULL THEN h.disk_free END,
		CASE WHEN coalesce(h.disk_total, 0) > 0 THEN h.capacity_at END,
		hs.intermittent, hs.availability, hs.ephemeral, hs.draining, hs.archived, hs.archived_at,
		ao.host IS NOT NULL, ao.max_concurrent_runs, ao.cpu_pct, ao.mem_pct, ao.mem_peak_pct,
		ao.load_per_cpu, ao.reserved_memory_bytes, ao.reserved_cpus, ao.min_disk_free_bytes, coalesce(ao.note, ''), ao.updated_at
		FROM host_status hs
		JOIN hosts h ON h.name = hs.name
		LEFT JOIN host_admission_overrides ao ON ao.host = hs.name`+hostWhere+`
		ORDER BY hs.name`, hostArgs...)
	if err != nil {
		return nil, err
	}
	hosts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Host, error) {
		var b Host
		var collected, started, providersAt, ovUpdated *time.Time
		var providers, projects []byte
		var hasOverride bool
		var ov AdmissionOverride
		p := &b.Report.Paseo
		if err := row.Scan(&b.Report.Name, &b.Report.Version, &collected, &b.LastSeen, &b.Online, &p.Connected, &p.Error,
			&p.StatusError, &p.Version, &p.Hostname, &p.Listen, &p.PID, &started, &providers, &providersAt, &projects, &b.Report.StartRetryKeys,
			&b.CapacityDiskFree, &b.CapacityAt,
			&b.Intermittent, &b.Availability, &b.Ephemeral, &b.Draining, &b.Archived, &b.ArchivedAt,
			&hasOverride, &ov.MaxConcurrentRuns, &ov.CPUPct, &ov.MemPct, &ov.MemPeakPct,
			&ov.LoadPerCPU, &ov.ReservedMemoryBytes, &ov.ReservedCPUs, &ov.MinDiskFreeBytes, &ov.Note, &ovUpdated); err != nil {
			return b, err
		}
		if hasOverride {
			ov.UpdatedAt = deref(ovUpdated)
			b.AdmissionOverride = &ov
		}
		b.Report.CollectedAt, p.StartedAt, p.ProvidersAt = deref(collected), deref(started), deref(providersAt)
		b.LastSeen = b.LastSeen.UTC()
		if err := json.Unmarshal(providers, &p.Providers); err != nil {
			return b, err
		}
		if err := json.Unmarshal(projects, &p.Projects); err != nil {
			return b, err
		}
		for i := range p.Providers {
			for _, name := range disabled {
				if p.Providers[i].Name == name {
					p.Providers[i].Available = false
				}
			}
		}
		if len(p.Providers) == 0 {
			p.Providers = nil
		}
		return b, nil
	})
	if err != nil {
		return nil, err
	}
	index := map[string]int{}
	for i := range hosts {
		index[hosts[i].Report.Name] = i
	}

	type key struct{ host, id string }
	agents := map[key][]AgentView{}
	agentWhere, agentArgs := scope.where("a.host", "a.workspace_id")
	rows, err = r.p.Query(ctx, `SELECT a.host, a.workspace_id, a.id, a.parent_id, a.title, a.provider, a.model, a.thinking,
		a.status, a.cwd, a.requires_attention, a.attention_reason, a.created_at, a.updated_at, a.last_user_message_at,
		EXISTS (SELECT 1 FROM permission_resolutions pr WHERE pr.host=a.host AND pr.agent_id=a.id AND pr.status='stuck' AND pr.cleared_at IS NULL),
		t.agent_id IS NOT NULL, (NOT EXISTS (SELECT 1 FROM agents live WHERE live.host = a.host AND live.id = a.id)
            AND EXISTS (SELECT 1 FROM archived_workflow_agents h WHERE h.host=a.host AND h.agent_id=a.id)),
		`+entryCount+`
		FROM `+agentTable+` a LEFT JOIN transcripts t ON t.host = a.host AND t.agent_id = a.id`+agentWhere+`
		ORDER BY a.host, a.status <> 'running', a.created_at DESC NULLS LAST, a.id`, agentArgs...)
	if err != nil {
		return nil, err
	}
	var host string
	var a AgentView
	var created, updated, lastMsg *time.Time
	if _, err := pgx.ForEachRow(rows, []any{&host, &a.WorkspaceID, &a.ID, &a.ParentID, &a.Title, &a.Provider, &a.Model,
		&a.Thinking, &a.Status, &a.Cwd, &a.RequiresAttention, &a.AttentionReason, &created, &updated, &lastMsg,
		&a.PermissionStuck, &a.TranscriptSynced, &a.Archived, &a.TranscriptEntries}, func() error {
		a.CreatedAt, a.UpdatedAt, a.LastUserMessageAt = deref(created), deref(updated), deref(lastMsg)
		k := key{host, a.WorkspaceID}
		agents[k] = append(agents[k], a)
		return nil
	}); err != nil {
		return nil, err
	}

	wsWhere, wsArgs := scope.where("host", "id")
	rows, err = r.p.Query(ctx, `SELECT host, id, listed, name, kind, status, directory, project, branch, dirty, additions,
		deletions, created_at, activity_at, last_user_message_at, project_root, tags
		FROM `+workspaceTable+wsWhere+`
		ORDER BY host, running_agents > 0 DESC, agents > 0 DESC,
		         greatest(activity_at, last_user_message_at, created_at) DESC NULLS LAST, name, id`, wsArgs...)
	if err != nil {
		return nil, err
	}
	var w WorkspaceAgents
	var wCreated, wActivity, wLastMsg *time.Time
	if _, err := pgx.ForEachRow(rows, []any{&host, &w.ID, &w.Listed, &w.Name, &w.Kind, &w.Status, &w.Directory, &w.Project,
		&w.Branch, &w.Dirty, &w.Additions, &w.Deletions, &wCreated, &wActivity, &wLastMsg, &w.ProjectRoot, &w.Tags}, func() error {
		w.CreatedAt, w.ActivityAt, w.LastUserMessageAt = deref(wCreated), deref(wActivity), deref(wLastMsg)
		if len(w.Tags) == 0 {
			w.Tags = nil
		}
		w.Agents = treeOrder(agents[key{host, w.ID}])
		if i, ok := index[host]; ok {
			hosts[i].Workspaces = append(hosts[i].Workspaces, w)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return hosts, nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// nullCount is n, or nil when it is not known (0).
func nullCount(n int64) *int64 {
	if n <= 0 {
		return nil
	}
	return &n
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.Truncate(time.Microsecond) // as pgx stores it; Postgres rounds one sent as text
	return &t
}

// deref is a nullable timestamp from the database, in UTC.
func deref(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

// treeOrder puts each sub-agent right after its parent, keeping the given order among siblings
// and among top-level agents. A sub-agent whose parent is not in the list counts as top-level.
func treeOrder(agents []AgentView) []AgentView {
	in := make(map[string]bool, len(agents))
	for _, a := range agents {
		in[a.ID] = true
	}
	children := map[string][]int{}
	var roots []int
	for i, a := range agents {
		if a.ParentID != "" && a.ParentID != a.ID && in[a.ParentID] {
			children[a.ParentID] = append(children[a.ParentID], i)
		} else {
			roots = append(roots, i)
		}
	}
	out := make([]AgentView, 0, len(agents))
	done := make([]bool, len(agents))
	var walk func(i int)
	walk = func(i int) {
		if done[i] {
			return
		}
		done[i] = true
		out = append(out, agents[i])
		for _, c := range children[agents[i].ID] {
			walk(c)
		}
	}
	for _, i := range roots {
		walk(i)
	}
	for i := range agents { // a parent loop has no root: keep its agents rather than drop them
		walk(i)
	}
	return out
}
