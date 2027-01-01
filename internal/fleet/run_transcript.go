package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/redact"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The transcripts of V2 runs. All that a run's host sends of them was said by the guest: which agents there
// are, whose child each is, and what they did. So an agent is taken only as one of the run's own, from the
// container and generation the run has now on the host it is placed on, and never under an id that the host's
// own Paseo, another run or a bot's turn has. It is kept in workflow_run_agents with its container_id, from
// which the recorded views show it, archived and closed. Nothing takes it for an agent of the host's Paseo.

var (
	// ErrNotRunContainer refuses a transcript from any container but the one the run has now.
	ErrNotRunContainer = errors.New("not from the run's container and generation")

	errNothingToStore = errors.New("nothing to store")
)

// containerRun is the run's container that a request is from.
type containerRun struct {
	account        int64
	id, container  string
	generation     int
	collect        string // the removal's command, for a run that has ended
	resend         bool
	limit          string
	entries, bytes int64 // what the server has of the agent's transcript after this batch
}

// StoreRunTranscript records what run's host read in its container: its agents, that it could not be read, or
// a batch of one agent's transcript.
func (r *Registry) StoreRunTranscript(ctx context.Context, account int64, host, run, collect string, in runner.RunTranscript, at time.Time) (runner.RunTranscriptAnswer, error) {
	c := &containerRun{account: account, id: run, container: in.ContainerID, generation: in.Generation, collect: collect}
	if in.Transcript != nil {
		b := snapshotBatch(host, *in.Transcript)
		b.Replace = !in.Append
		err := r.storeTranscript(ctx, b, at, c)
		switch {
		case errors.Is(err, errNothingToStore):
			err = nil
		case errors.Is(err, ErrEpochChanged):
			c.resend, err = true, nil
		}
		return runner.RunTranscriptAnswer{Resend: c.resend, Limit: c.limit}, err
	}
	var ans runner.RunTranscriptAnswer
	err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		if len(in.Agents) > 0 {
			// A new agent's foreign key locks the run: before its container, as whoever locks both does.
			if _, err := tx.Exec(ctx, "SELECT 1 FROM workflow_runs WHERE id = $1 AND account_id = $2 FOR KEY SHARE", run, account); err != nil {
				return err
			}
		}
		if err := c.bind(ctx, tx, host, at); err != nil {
			return err
		}
		changed := false
		if err := tx.QueryRow(ctx, `UPDATE containers n SET state = CASE
					WHEN $2 THEN jsonb_build_object('transcripts_unread_since', $3::timestamptz) || o.state
					ELSE jsonb_strip_nulls(o.state || jsonb_build_object('transcripts_unread_since', NULL, 'transcripts_omitted', nullif($4::int, 0))) END
			FROM containers o WHERE n.run_id = $1 AND n.current AND o.id = n.id
			RETURNING (o.state ? 'transcripts_unread_since') <> $2
				OR coalesce((o.state ->> 'transcripts_omitted')::int, 0) <> coalesce((n.state ->> 'transcripts_omitted')::int, 0)`,
			run, in.Unreadable, at, max(in.Omitted, 0)).Scan(&changed); err != nil {
			return err
		}
		if len(in.Agents) > 0 {
			var err error
			if ans, err = c.recordAgents(ctx, tx, host, in.Agents, at); err != nil {
				return err
			}
			changed = true
		}
		if !changed {
			return nil
		}
		_, err := tx.Exec(ctx, notifySQL, WorkflowRunTopic(run))
		return err
	})
	return ans, err
}

// bind checks that the request is from the container the run has now, and keeps a newer one from replacing it
// until tx is over. An ended run's is taken only for the command that removes it, while its host runs it.
func (c *containerRun) bind(ctx context.Context, tx pgx.Tx, host string, at time.Time) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM containers rc JOIN workflow_runs r ON r.id = rc.run_id AND rc.current
		WHERE r.id = $1 AND r.account_id = $2 AND r.runtime = 'container' AND r.host = $3
		  AND rc.host = $3 AND rc.container_id = $4 AND rc.generation = $5 AND rc.status <> 'removed'
		  AND ($6::text = '' AND r.finished_at IS NULL OR $6 <> '' AND r.status IN ('succeeded', 'failed', 'canceled') AND EXISTS (
				SELECT FROM commands k WHERE k.id = r.archive_command AND k.id::text = $6 AND k.host = $3
				  AND k.kind = 'run_container_remove' AND k.run_id = r.id
				  AND k.status IN ('sent', 'running') AND k.expires_at > $7))
		FOR NO KEY UPDATE OF rc`, c.id, c.account, host, c.container, c.generation, c.collect, at).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotRunContainer
	}
	return err
}

// guestAgentID is what an agent's id may be: it goes into the addresses of pages.
var guestAgentID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// guestWord is a provider's, model's or thinking level's name.
var guestWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._:/@+\[\]()-]{0,119}$`)

func word(s string) string {
	if guestWord.MatchString(s) {
		return s
	}
	return ""
}

func guestTitle(s string) string {
	s, _ = redact.Stored(strings.ReplaceAll(s, "\x00", "\uFFFD"))
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

// recordAgents keeps the container's agents. It answers those it refuses, and where the transcripts of the
// others end here: at the earliest tool call still running, if any, whose end the host may have to send.
func (c *containerRun) recordAgents(ctx context.Context, tx pgx.Tx, host string, agents []runner.RunTranscriptAgent, at time.Time) (runner.RunTranscriptAnswer, error) {
	type agent struct {
		ID        string    `json:"id"`
		Parent    string    `json:"parent"`
		Title     string    `json:"title"`
		Provider  string    `json:"provider"`
		Model     string    `json:"model"`
		Thinking  string    `json:"thinking"`
		Status    string    `json:"status"`
		CreatedAt time.Time `json:"created_at"`
	}
	ans := runner.RunTranscriptAnswer{Cursors: map[string]runner.TranscriptCursor{}}
	list := []agent{}
	seen := map[string]bool{}
	for _, a := range agents {
		if !guestAgentID.MatchString(a.ID) || seen[a.ID] {
			ans.Refused = append(ans.Refused, a.ID)
			continue
		}
		seen[a.ID] = true
		if !slices.Contains([]string{"initializing", "running", "idle", "error"}, a.Status) {
			a.Status = "closed"
		}
		if a.CreatedAt.IsZero() || a.CreatedAt.After(at) {
			a.CreatedAt = at
		}
		list = append(list, agent{ID: a.ID, Parent: a.Parent, Title: guestTitle(a.Title), Provider: word(a.Provider), Model: word(a.Model),
			Thinking: word(a.Thinking), Status: a.Status, CreatedAt: a.CreatedAt})
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return ans, err
	}
	// A parent outside the run is left out: the guest names it, and who started an agent decides what it may do.
	rows, err := tx.Query(ctx, `WITH x AS (
			SELECT * FROM jsonb_to_recordset($3::jsonb) AS x(id text, parent text, title text, provider text, model text, thinking text, status text, created_at timestamptz)
		), mine AS MATERIALIZED (
			SELECT x.* FROM x WHERE NOT EXISTS (SELECT FROM agents a WHERE a.host = $2 AND a.id = x.id)
			  AND NOT EXISTS (SELECT FROM workflow_run_agents o WHERE o.host = $2 AND o.agent_id = x.id AND (o.run_id <> $1 OR o.container_id = ''))
			  AND NOT EXISTS (SELECT FROM bot_turn_agents o WHERE o.host = $2 AND o.agent_id = x.id)
			  AND NOT EXISTS (SELECT FROM bot_turns o WHERE o.host = $2 AND o.agent_id = x.id AND o.agent_id <> '')
			  AND NOT EXISTS (SELECT FROM workflow_runs o WHERE o.host = $2 AND o.id <> $1 AND o.orchestrator_id = x.id AND o.orchestrator_id <> '')
			  AND NOT EXISTS (SELECT FROM workflow_runs o WHERE o.host = $2 AND o.id <> $1 AND o.project_agent_id = x.id AND o.project_agent_id <> '')
			  AND (EXISTS (SELECT FROM workflow_run_agents o WHERE o.run_id = $1 AND o.host = $2 AND o.agent_id = x.id)
				OR NOT EXISTS (SELECT FROM transcripts t WHERE t.host = $2 AND t.agent_id = x.id))
		)
		INSERT INTO workflow_run_agents AS k (run_id, host, agent_id, agent, workspace, captured_at, archived, container_id)
		SELECT r.id, $2, m.id,
			jsonb_build_object('host', $2::text, 'id', m.id, 'workspace_id', 'run-' || r.id, 'title', m.title, 'provider', m.provider,
				'parent_id', CASE WHEN m.parent <> m.id AND (EXISTS (SELECT FROM mine p WHERE p.id = m.parent)
					OR EXISTS (SELECT FROM workflow_run_agents p WHERE p.run_id = $1 AND p.host = $2 AND p.agent_id = m.parent)) THEN m.parent ELSE '' END,
				'model', m.model, 'thinking', m.thinking, 'status', m.status, 'cwd', '', 'requires_attention', false, 'attention_reason', '',
				'created_at', greatest(m.created_at, r.created_at), 'updated_at', $4::timestamptz),
			jsonb_build_object('host', $2::text, 'id', 'run-' || r.id, 'name', r.title, 'kind', 'directory', 'directory', '', 'project', '', 'project_root', '',
				'branch', '', 'dirty', false, 'additions', 0, 'deletions', 0, 'tags', '[]'::jsonb, 'created_at', r.created_at),
			$4, true, $5
		FROM mine m, workflow_runs r WHERE r.id = $1
		ON CONFLICT (run_id, host, agent_id) DO UPDATE SET agent = excluded.agent, workspace = excluded.workspace,
			captured_at = greatest(k.captured_at, excluded.captured_at), container_id = excluded.container_id
		RETURNING agent_id`, c.id, host, raw, at, c.container)
	if err != nil {
		return ans, err
	}
	kept, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return ans, err
	}
	for _, a := range list {
		if !slices.Contains(kept, a.ID) {
			ans.Refused = append(ans.Refused, a.ID)
		}
	}
	rows, err = tx.Query(ctx, `SELECT t.agent_id, t.epoch, coalesce(e.seq_start, 0), coalesce(e.seq_end, 0)
		FROM transcripts t LEFT JOIN LATERAL (
			SELECT x.seq_start, x.seq_end FROM transcript_entries x WHERE x.host = t.host AND x.agent_id = t.agent_id
			ORDER BY x.kind = 'tool_call' AND x.status = 'running' DESC,
				CASE WHEN x.kind = 'tool_call' AND x.status = 'running' THEN x.seq_start ELSE -x.seq_start END LIMIT 1) e ON true
		WHERE t.host = $1 AND t.agent_id = ANY($2)`, host, kept)
	if err != nil {
		return ans, err
	}
	var id string
	var cur runner.TranscriptCursor
	_, err = pgx.ForEachRow(rows, []any{&id, &cur.Epoch, &cur.LastSeqStart, &cur.LastSeqEnd}, func() error {
		ans.Cursors[id] = cur
		return nil
	})
	return ans, err
}

// admit takes a batch of an agent recordAgents kept from this same container, and cuts it where the agent's or
// the run's limit is reached. What is stored by then stays: such a transcript takes no more, not even in place
// of it.
func (c *containerRun) admit(ctx context.Context, tx pgx.Tx, b *hostclient.TranscriptBatch, at time.Time) error {
	if err := c.bind(ctx, tx, b.Host, at); err != nil {
		return err
	}
	var others int64
	err := tx.QueryRow(ctx, `SELECT k.transcript_entries, k.transcript_bytes, k.transcript_limit,
			(SELECT coalesce(sum(o.transcript_bytes), 0)::bigint FROM workflow_run_agents o WHERE o.run_id = k.run_id AND (o.host, o.agent_id) <> (k.host, k.agent_id))
		FROM workflow_run_agents k WHERE k.run_id = $1 AND k.host = $2 AND k.agent_id = $3 AND k.container_id = $4
		  AND NOT EXISTS (SELECT FROM agents a WHERE a.host = $2 AND a.id = $3)
		FOR UPDATE OF k`, c.id, b.Host, b.AgentID, c.container).Scan(&c.entries, &c.bytes, &c.limit, &others)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknownAgent
	}
	if err != nil {
		return err
	}
	if c.limit != "" || len(b.Entries) == 0 {
		return errNothingToStore
	}
	seqs, items := make([]int32, len(b.Entries)), make([]string, len(b.Entries))
	for i, e := range b.Entries {
		seqs[i], items[i] = int32(e.SeqStart), string(e.Item) //nolint:gosec // validated to fit an int32
	}
	if b.Replace {
		c.entries, c.bytes = 0, 0
	}
	// Sizes are of the JSON as Postgres writes it, before and after, so that the sum never drifts.
	rows, err := tx.Query(ctx, `SELECT octet_length(x.item::jsonb::text), CASE WHEN $5 THEN NULL ELSE octet_length(e.item::text) END
		FROM unnest($3::int[], $4::text[]) WITH ORDINALITY AS x(seq, item, n)
		LEFT JOIN transcript_entries e ON e.host = $1 AND e.agent_id = $2 AND e.seq_start = x.seq ORDER BY x.n`,
		b.Host, b.AgentID, seqs, items, b.Replace)
	if err != nil {
		return err
	}
	type size struct {
		New int64
		Old *int64
	}
	sizes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[size])
	if err != nil {
		return err
	}
	for i, s := range sizes {
		entries, bytes := c.entries, c.bytes+s.New
		if s.Old != nil {
			bytes -= *s.Old
		} else {
			entries++
		}
		switch {
		case entries > runner.MaxBotTranscriptEntries, bytes > runner.MaxBotTranscriptBytes:
			c.limit = "agent"
		case bytes+others > runner.MaxRunTranscriptBytes:
			c.limit = "run"
		}
		if c.limit != "" {
			b.Entries = b.Entries[:i]
			break
		}
		c.entries, c.bytes = entries, bytes
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_run_agents SET transcript_entries = $4, transcript_bytes = $5, transcript_limit = $6
		WHERE run_id = $1 AND host = $2 AND agent_id = $3`, c.id, b.Host, b.AgentID, c.entries, c.bytes, c.limit)
	if err != nil || c.limit == "" {
		return err
	}
	_, err = tx.Exec(ctx, notifySQL, WorkflowRunTopic(c.id)) // the run's page says so
	return err
}

// RunContainerAgent is what the server knows of an agent of a run's container beyond its archived record.
type RunContainerAgent struct {
	Status string // closed once its container is gone
	Limit  string // workflow_run_agents.transcript_limit
}

// RunContainerAgent is agentID on host, if it is a run container's; nil if it is not.
func (r *Registry) RunContainerAgent(ctx context.Context, host, agentID string) (*RunContainerAgent, error) {
	var a RunContainerAgent
	err := r.p.QueryRow(ctx, `SELECT `+ContainerAgentStatus+`, h.transcript_limit
		FROM workflow_run_agents h JOIN workflow_runs r ON r.id = h.run_id
		WHERE h.host = $1 AND h.agent_id = $2 AND h.container_id <> '' AND NOT EXISTS (SELECT FROM agents a WHERE a.host = $1 AND a.id = $2)`,
		host, agentID).Scan(&a.Status, &a.Limit)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ContainerAgentStatus is the status of agent h (workflow_run_agents) of run r's container: as its host last
// read it, and closed once the run has ended or has another container.
const ContainerAgentStatus = `CASE WHEN r.finished_at IS NULL AND EXISTS (SELECT 1 FROM containers rc
	WHERE rc.run_id = h.run_id AND rc.current AND rc.host = h.host AND rc.container_id = h.container_id AND rc.removed_at IS NULL)
	THEN h.agent ->> 'status' ELSE 'closed' END`
