package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/redact"
)

var (
	// ErrEpochChanged refuses an append the server cannot place: no transcript yet, or one of another
	// epoch. The host sends the transcript whole instead.
	ErrEpochChanged = errors.New("transcript epoch changed: send it whole")
	// ErrUnknownAgent refuses a transcript of an agent the host has not reported.
	ErrUnknownAgent = errors.New("agent not reported by this host")
)

type Transcript struct {
	Epoch    string
	SyncedAt time.Time
	Entries  []Entry
}

// Entry is a transcript entry with the columns read from its item.
type Entry struct {
	hostclient.TranscriptEntry
	Kind, Tool, Status, Text string
}

// StoreTranscript stores a batch of an agent's transcript as its host sent it, without the secrets in
// it (storable). Everything that keeps or reads the entries later works from what is stored.
func (r *Registry) StoreTranscript(ctx context.Context, b hostclient.TranscriptBatch, at time.Time) error {
	return r.storeTranscript(ctx, b, at, nil)
}

func (r *Registry) storeTranscript(ctx context.Context, b hostclient.TranscriptBatch, at time.Time, owner containerOwner) error {
	// Before the transaction: hiding a large batch's secrets takes a while, and it holds locks others wait for.
	b.Entries = slices.Clone(b.Entries)
	for i := range b.Entries {
		item, err := storable(b.Entries[i].Item)
		if err != nil {
			return err
		}
		b.Entries[i].Item = item
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		if owner != nil {
			if err := owner.admit(ctx, tx, &b, at); err != nil {
				return err
			}
		} else {
			var known bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recorded_agents WHERE host = $1 AND id = $2)
				AND NOT EXISTS (SELECT FROM bot_turn_agents WHERE host = $1 AND agent_id = $2 AND agent ? 'container_turn')
				AND NOT EXISTS (SELECT FROM workflow_run_agents h WHERE h.host = $1 AND h.agent_id = $2 AND h.container_id <> ''
					AND NOT EXISTS (SELECT FROM agents a WHERE a.host = $1 AND a.id = $2))`, b.Host, b.AgentID).Scan(&known); err != nil {
				return err
			}
			if !known {
				return ErrUnknownAgent
			}
		}
		if b.Replace {
			if _, err := tx.Exec(ctx, "DELETE FROM transcripts WHERE host = $1 AND agent_id = $2", b.Host, b.AgentID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ($1, $2, $3, $4)",
				b.Host, b.AgentID, b.Epoch, at); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, "UPDATE transcripts SET synced_at = $4 WHERE host = $1 AND agent_id = $2 AND epoch = $3",
				b.Host, b.AgentID, b.Epoch, at)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrEpochChanged
			}
		}
		for _, e := range b.Entries {
			if _, err := tx.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, turn_id, provider, at, item, received_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (host, agent_id, seq_start) DO UPDATE SET seq_end = EXCLUDED.seq_end, turn_id = EXCLUDED.turn_id,
				provider = EXCLUDED.provider, at = EXCLUDED.at, item = EXCLUDED.item, received_at = EXCLUDED.received_at`,
				b.Host, b.AgentID, e.SeqStart, e.SeqEnd, e.TurnID, e.Provider, nullTime(e.At), []byte(e.Item), at); err != nil {
				return err
			}
		}
		if b.WholeAt != nil {
			if _, err := tx.Exec(ctx, "UPDATE transcripts SET whole_at = greatest(whole_at, $3) WHERE host = $1 AND agent_id = $2",
				b.Host, b.AgentID, *b.WholeAt); err != nil {
				return err
			}
		}
		if owner == nil { // A guest cannot report trouble with a host login.
			if err := recordInterruptions(ctx, tx, b.Host, b.AgentID, b.Entries, at); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, notifySQL, TranscriptTopic(b.Host, b.AgentID))
		return err
	})
}

func (r *Registry) TranscriptCursors(ctx context.Context, host string) (map[string]hostclient.TranscriptCursor, error) {
	rows, err := r.p.Query(ctx, `WITH live_gaps AS (
			SELECT agent_id
			FROM (
				SELECT e.agent_id, e.kind, e.seq_start, e.seq_end,
				       max(e.seq_end) OVER (PARTITION BY e.agent_id ORDER BY e.seq_start ROWS UNBOUNDED PRECEDING) AS max_end,
				       lead(e.seq_start) OVER (PARTITION BY e.agent_id ORDER BY e.seq_start) AS next_seq
				FROM transcript_entries e
				JOIN agents a ON a.host = e.host AND a.id = e.agent_id
				WHERE e.host = $1
			) o
			WHERE o.kind IN ('assistant_message', 'reasoning')
			  AND o.seq_start = o.seq_end
			  AND o.next_seq > o.max_end + 1
			GROUP BY agent_id
		)
		SELECT t.agent_id, t.epoch,
		       CASE WHEN g.agent_id IS NOT NULL THEN 0 ELSE coalesce(max(e.seq_start), 0) END,
		       CASE WHEN g.agent_id IS NOT NULL THEN 0 ELSE coalesce(max(e.seq_end), 0) END
		FROM transcripts t
		LEFT JOIN transcript_entries e ON e.host = t.host AND e.agent_id = t.agent_id
		LEFT JOIN live_gaps g ON g.agent_id = t.agent_id
		WHERE t.host = $1 AND NOT EXISTS (SELECT FROM bot_turn_agents k
			WHERE k.host = t.host AND k.agent_id = t.agent_id AND k.agent ? 'container_turn')
		  AND NOT EXISTS (SELECT FROM workflow_run_agents k WHERE k.host = t.host AND k.agent_id = t.agent_id AND k.container_id <> '')
		GROUP BY t.agent_id, t.epoch, g.agent_id`, host)
	if err != nil {
		return nil, err
	}
	out := map[string]hostclient.TranscriptCursor{}
	var id string
	var c hostclient.TranscriptCursor
	_, err = pgx.ForEachRow(rows, []any{&id, &c.Epoch, &c.LastSeqStart, &c.LastSeqEnd}, func() error {
		out[id] = c
		return nil
	})
	return out, err
}

// Transcript is agentID's transcript on host from seq fromSeq on (0 for all), in seq order;
// pgx.ErrNoRows when none is synced.
func (r *Registry) Transcript(ctx context.Context, host, agentID string, fromSeq int) (Transcript, error) {
	return r.TranscriptPage(ctx, host, agentID, fromSeq, 0)
}

// TranscriptPage is Transcript limited to its first limit entries (0 for all).
func (r *Registry) TranscriptPage(ctx context.Context, host, agentID string, fromSeq, limit int) (Transcript, error) {
	var t Transcript
	if err := r.p.QueryRow(ctx, "SELECT epoch, synced_at FROM transcripts WHERE host = $1 AND agent_id = $2", host, agentID).
		Scan(&t.Epoch, &t.SyncedAt); err != nil {
		return t, err
	}
	t.SyncedAt = t.SyncedAt.UTC()
	rows, err := r.p.Query(ctx, `SELECT seq_start, seq_end, turn_id, provider, at, item, kind, tool, status, text
		FROM transcript_entries WHERE host = $1 AND agent_id = $2 AND seq_start >= $3 ORDER BY seq_start
		LIMIT nullif($4::int, 0)`, host, agentID, fromSeq, limit)
	if err != nil {
		return t, err
	}
	var e Entry
	var at *time.Time
	var item []byte
	_, err = pgx.ForEachRow(rows, []any{&e.SeqStart, &e.SeqEnd, &e.TurnID, &e.Provider, &at, &item, &e.Kind, &e.Tool,
		&e.Status, &e.Text}, func() error {
		e.At, e.Item = deref(at), json.RawMessage(append([]byte(nil), item...))
		t.Entries = append(t.Entries, e)
		return nil
	})
	return t, err
}

// TranscriptTail is agentID's last limit entries on host before seq before (0: the latest), in
// seq order, and the first of them when the transcript has entries before it (0 when it has
// none); pgx.ErrNoRows when none is synced.
func (r *Registry) TranscriptTail(ctx context.Context, host, agentID string, before, limit int) (Transcript, int, error) {
	var t Transcript
	if err := r.p.QueryRow(ctx, "SELECT epoch, synced_at FROM transcripts WHERE host = $1 AND agent_id = $2", host, agentID).
		Scan(&t.Epoch, &t.SyncedAt); err != nil {
		return t, 0, err
	}
	t.SyncedAt = t.SyncedAt.UTC()
	// one more than limit, to see whether any come before
	rows, err := r.p.Query(ctx, `SELECT * FROM (SELECT seq_start, seq_end, turn_id, provider, at, item, kind, tool, status, text
		FROM transcript_entries WHERE host = $1 AND agent_id = $2 AND ($3 = 0 OR seq_start < $3)
		ORDER BY seq_start DESC LIMIT $4 + 1) e ORDER BY seq_start`, host, agentID, before, limit)
	if err != nil {
		return t, 0, err
	}
	var e Entry
	var at *time.Time
	var item []byte
	_, err = pgx.ForEachRow(rows, []any{&e.SeqStart, &e.SeqEnd, &e.TurnID, &e.Provider, &at, &item, &e.Kind, &e.Tool,
		&e.Status, &e.Text}, func() error {
		e.At, e.Item = deref(at), json.RawMessage(append([]byte(nil), item...))
		t.Entries = append(t.Entries, e)
		return nil
	})
	if err != nil || len(t.Entries) <= limit {
		return t, 0, err
	}
	t.Entries = t.Entries[1:]
	return t, t.Entries[0].SeqStart, nil
}

// TranscriptCounts are how many entries agentID's transcript on host has, how many of them are
// user messages (its turns) and how many tool calls.
func (r *Registry) TranscriptCounts(ctx context.Context, host, agentID string) (entries, turns, tools int, err error) {
	err = r.p.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE kind = 'user_message'), count(*) FILTER (WHERE kind = 'tool_call')
		FROM transcript_entries WHERE host = $1 AND agent_id = $2`, host, agentID).Scan(&entries, &turns, &tools)
	return entries, turns, tools, err
}

// storable is item ready for its jsonb column, with the secrets in its strings hidden (redact.JSON).
// Postgres text cannot hold NUL, which tool output sometimes carries: each NUL in a string becomes
// U+FFFD.
func storable(item json.RawMessage) (json.RawMessage, error) {
	if !json.Valid(item) {
		return nil, errors.New("transcript entry item is not JSON")
	}
	// Half of a surrogate pair, as from output cut in the middle of a character, is JSON to Go but not to
	// Postgres: decoding it leaves U+FFFD too.
	if bytes.Contains(item, []byte(`\u0000`)) || bytes.Contains(item, []byte(`\ud`)) || bytes.Contains(item, []byte(`\uD`)) {
		var v any
		dec := json.NewDecoder(bytes.NewReader(item))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(replaceNUL(v)); err != nil {
			return nil, err
		}
		item = bytes.TrimRight(buf.Bytes(), "\n")
	}
	item, _, err := redact.JSON(item)
	return item, err
}

func replaceNUL(v any) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, "\x00", "\uFFFD")
	case []any:
		for i := range x {
			x[i] = replaceNUL(x[i])
		}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[strings.ReplaceAll(k, "\x00", "\uFFFD")] = replaceNUL(val)
		}
		return out
	}
	return v
}

// TranscriptEntry is the entry of agentID's transcript that starts at seq; pgx.ErrNoRows when none.
func (r *Registry) TranscriptEntry(ctx context.Context, host, agentID string, seq int) (Entry, error) {
	var e Entry
	var at *time.Time
	var item []byte
	err := r.p.QueryRow(ctx, `SELECT seq_start, seq_end, turn_id, provider, at, item, kind, tool, status, text
		FROM transcript_entries WHERE host = $1 AND agent_id = $2 AND seq_start = $3`, host, agentID, seq).
		Scan(&e.SeqStart, &e.SeqEnd, &e.TurnID, &e.Provider, &at, &item, &e.Kind, &e.Tool, &e.Status, &e.Text)
	e.At, e.Item = deref(at), json.RawMessage(item)
	return e, err
}

// AccountHostNames are the names of the hosts in host's account, fleet names and the machine
// hostnames they last reported, sorted: the stream's hello gives them to the host for preflight,
// which keeps them out of a public repository.
func (r *Registry) AccountHostNames(ctx context.Context, host string) ([]string, error) {
	rows, err := r.p.Query(ctx, `SELECT DISTINCT n.name
		FROM host_keys me
		JOIN host_keys k ON k.account_id = me.account_id
		LEFT JOIN hosts h ON h.name = k.host
		CROSS JOIN LATERAL (VALUES (k.host), (h.hostname)) AS n(name)
		WHERE me.host = $1 AND coalesce(n.name, '') <> ''
		ORDER BY n.name`, host)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// RecentIDsWindow is how far back AccountPrivate's runs and proposals go (unfinished runs are
// sent whatever their age): the ids a commit is likely to name.
const RecentIDsWindow = 30 * 24 * time.Hour

// maxRecentIDs bounds the ids sent to a host, and maxSecretNames the secret names.
const (
	maxRecentIDs   = 20000
	maxSecretNames = 5000
)

// AccountPrivate is what a public repository on host must not name, from its account's own data:
// the private repositories (owner/name) its hosts report, its recent runs and proposals,
// and its secret catalog's names (an ask's or launch secret's, a proposal's secret slot's, a broker
// entry's; never a value). The host's commit hooks refuse them (hostclient.HostHooks).
func (r *Registry) AccountPrivate(ctx context.Context, host string) (*hostclient.FleetPrivate, error) {
	rows, err := r.p.Query(ctx, `SELECT DISTINCT p ->> 'originUrl'
		FROM host_keys me
		JOIN host_keys k ON k.account_id = me.account_id
		JOIN hosts h ON h.name = k.host
		CROSS JOIN LATERAL jsonb_array_elements(h.projects) p
		WHERE me.host = $1 AND p ->> 'visibility' = 'private' AND coalesce(p ->> 'originUrl', '') <> ''`, host)
	if err != nil {
		return nil, err
	}
	origins, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := &hostclient.FleetPrivate{Repos: []string{}, IDs: []hostclient.RecentID{}}
	for _, o := range origins {
		if slug := strings.ToLower(hostclient.RepoSlug(o)); slug != "" && !slices.Contains(out.Repos, slug) {
			out.Repos = append(out.Repos, slug)
		}
	}
	slices.Sort(out.Repos)
	rows, err = r.p.Query(ctx, `WITH me AS (SELECT account_id FROM host_keys WHERE host = $1)
		SELECT kind, id FROM (
			SELECT 'run' AS kind, w.id::text AS id, w.created_at FROM workflow_runs w, me
			WHERE w.account_id = me.account_id
			  AND (w.created_at > now() - $2::interval OR w.status IN ('queued', 'finding_project', 'starting', 'running', 'waiting', 'parked_signoff', 'stalled'))
			UNION ALL
			SELECT 'proposal', p.id::text, p.created_at FROM workflow_proposals p, me
			WHERE p.account_id = me.account_id AND p.created_at > now() - $2::interval
		) ids
		ORDER BY created_at DESC, kind, id
		LIMIT $3`, host, fmt.Sprintf("%d seconds", int64(RecentIDsWindow/time.Second)), maxRecentIDs)
	if err != nil {
		return nil, err
	}
	out.IDs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (hostclient.RecentID, error) {
		var id hostclient.RecentID
		return id, row.Scan(&id.Kind, &id.ID)
	})
	if err != nil {
		return nil, err
	}
	rows, err = r.p.Query(ctx, `WITH me AS (SELECT account_id FROM host_keys WHERE host = $1)
		SELECT DISTINCT name FROM (
			SELECT s.name FROM workflow_run_secrets s, me WHERE s.account_id = me.account_id
			UNION ALL
			SELECT slot ->> 'name' FROM workflow_proposals p, me,
				jsonb_array_elements(CASE jsonb_typeof(p.secret_slots) WHEN 'array' THEN p.secret_slots ELSE '[]' END) slot
			WHERE p.account_id = me.account_id
			UNION ALL
			SELECT e.object_id FROM audit e, me WHERE e.account_id = me.account_id AND e.object_kind = 'secret'
			  -- Git credentials, proxy reads and pushes, and even denied fetches can name
			  -- a repository. Match the broker's normalized address, as preflight does.
			  AND NOT (e.object_id COLLATE "C" ~ '^github[.]com/[a-z0-9][a-z0-9-]{0,38}/[a-z0-9._-]{1,100}$'
			           AND e.object_id !~ '(/[.]{1,2}|[.]git)$')
		) names
		WHERE btrim(coalesce(name, '')) <> ''
		ORDER BY name
		LIMIT $2`, host, maxSecretNames)
	if err != nil {
		return nil, err
	}
	if out.Secrets, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, err
	}
	if out.Secrets == nil {
		out.Secrets = []string{}
	}
	return out, nil
}

// AccountIDForHost returns the account ID owning host, or 0 if not found.
func (r *Registry) AccountIDForHost(ctx context.Context, host string) (int64, error) {
	var acct int64
	err := r.p.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = $1`, host).Scan(&acct)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return acct, err
}

// AccountDevboxHostKeys returns the pinned SSH host keys of all active burst devboxes belonging
// to host's account so fleet hosts can update their known_hosts without disabling host-key checks.
func (r *Registry) AccountDevboxHostKeys(ctx context.Context, host, tailnetDomain string) ([]hostclient.KnownHost, error) {
	rows, err := r.p.Query(ctx, `SELECT d.host_name,
		coalesce(nullif(d.ssh_host_key, ''), coalesce(h.ssh_host_key, '')),
		coalesce(h.tailscale_ip, '')
		FROM host_keys me
		JOIN devbox_instances d ON d.account_id = me.account_id
		LEFT JOIN hosts h ON h.name = d.host_name
		WHERE me.host = $1
		  AND d.state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining')
		  AND coalesce(nullif(d.ssh_host_key, ''), coalesce(h.ssh_host_key, '')) <> ''
		ORDER BY d.host_name`, host)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hostclient.KnownHost, error) {
		var kh hostclient.KnownHost
		kh.Domain = tailnetDomain
		return kh, row.Scan(&kh.Host, &kh.PublicKey, &kh.IP)
	})
	if out == nil {
		out = []hostclient.KnownHost{}
	}
	return out, err
}
