package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

// Record is one request through the gateway, as gateway_requests stores it: counts and timings,
// never a body, a header or a token.
type Record struct {
	AccountID    int64  `json:"account_id"`
	RunID        string `json:"run_id,omitempty"`
	BotID        string `json:"bot_id,omitempty"`
	BotTurnID    string `json:"bot_turn_id,omitempty"`
	RoutineID    string `json:"routine_id,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
	Host         string `json:"host"`
	Provider     string `json:"provider"`
	LoginID      string `json:"login_id,omitempty"`
	Path         string `json:"path"`
	// ClientSession is the session id the client sent, when it is a UUID; ClientSessionState says
	// whether it sent one (Provider.clientSession). "" state: not read (stored as unrecorded).
	ClientSession      string `json:"client_session,omitempty"`
	ClientSessionState string `json:"client_session_state,omitempty"`
	// Generation is how a run's Cloud Code generation call labels itself (GenerationAgent,
	// GenerationCheckpoint or GenerationUnclassified; classifyGeneration). "": not classified
	// (stored as unrecorded).
	Generation string `json:"generation_kind,omitempty"`
	Status     int    `json:"status"` // 0: no response
	ErrorType  string `json:"error_type,omitempty"`
	Usage
	BytesUp   int64     `json:"bytes_up"`
	BytesDown int64     `json:"bytes_down"`
	StartedAt time.Time `json:"started_at"`
	TTFB      *int      `json:"ttfb_ms,omitempty"`     // milliseconds to the response's headers
	Duration  *int      `json:"duration_ms,omitempty"` // milliseconds to the end
	// Quota is the login's quota headers from the response, which become gateway_login_state.
	Quota   map[string]string `json:"quota,omitempty"`
	QuotaAt time.Time         `json:"quota_at,omitzero"` // HTTP headers or the WebSocket quota frame, including when cached
	// FailoverFrom is the attempt this request retried on another login after a rate limit: it is
	// written first, and this row's failover_from names it.
	FailoverFrom *Record `json:"failover_from,omitempty"`
}

// Store writes a batch of records. It drops (and counts) records the database refuses as they
// are, such as one whose account was deleted meanwhile, and fails only when the batch should be
// tried again.
type Store interface {
	Write(ctx context.Context, recs []Record) (dropped int, err error)
}

// Defaults for a Recorder's zero fields.
const (
	DefaultSpoolMax   = 64 << 20
	DefaultFlushEvery = time.Second
	recorderBuffer    = 4096
	replayChunk       = 500
)

// spoolFile holds records not yet written, one JSON object a line, in the spool directory.
const spoolFile = "gateway_requests.jsonl"

// Recorder writes request records asynchronously: Record never blocks a request. A background
// loop writes what has queued every FlushEvery, in one transaction. While the database is
// unreachable, records go to a spool file on local disk, bounded by SpoolMax (past it, new records
// are dropped and counted in the log), and the spool is replayed, oldest first, once the database
// is back, including by the next process if this one stops first.
type Recorder struct {
	Store      Store
	SpoolDir   string
	SpoolMax   int64         // zero: DefaultSpoolMax
	FlushEvery time.Duration // zero: DefaultFlushEvery
	Logf       func(format string, args ...any)

	once    sync.Once
	ch      chan Record
	spoolMu sync.Mutex
	failing bool // the last write failed; logged once until one succeeds
}

func (r *Recorder) init() { r.once.Do(func() { r.ch = make(chan Record, recorderBuffer) }) }

func (r *Recorder) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Record queues rec, or spools it at once if the queue is full.
func (r *Recorder) Record(rec Record) {
	r.init()
	select {
	case r.ch <- rec:
	default:
		r.spool([]Record{rec})
	}
}

// Run writes queued records until ctx ends, then writes (or spools) what is left and returns.
func (r *Recorder) Run(ctx context.Context) {
	r.init()
	every := r.FlushEvery
	if every <= 0 {
		every = DefaultFlushEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			r.flush(final, r.drain())
			cancel()
			return
		case <-t.C:
			r.flush(ctx, r.drain())
		}
	}
}

func (r *Recorder) drain() []Record {
	var batch []Record
	for {
		select {
		case rec := <-r.ch:
			batch = append(batch, rec)
		default:
			return batch
		}
	}
}

// flush replays the spool first, so records land in order, then writes batch; whatever cannot
// be written is spooled.
func (r *Recorder) flush(ctx context.Context, batch []Record) {
	if err := r.replay(ctx); err != nil {
		r.fail(err)
		r.spool(batch)
		return
	}
	if len(batch) == 0 {
		return
	}
	dropped, err := r.Store.Write(ctx, batch)
	if err != nil {
		r.fail(err)
		r.spool(batch)
		return
	}
	r.ok()
	if dropped > 0 {
		r.logf("gateway: dropped %d request records the database refused", dropped)
	}
}

func (r *Recorder) fail(err error) {
	if !r.failing {
		r.logf("gateway: cannot write request records, spooling to disk until the database is back: %v", err)
	}
	r.failing = true
}

func (r *Recorder) ok() {
	if r.failing {
		r.logf("gateway: writing request records again")
	}
	r.failing = false
}

func (r *Recorder) spoolPath() string { return filepath.Join(r.SpoolDir, spoolFile) }

func (r *Recorder) spoolMax() int64 {
	if r.SpoolMax > 0 {
		return r.SpoolMax
	}
	return DefaultSpoolMax
}

// spool appends recs to the spool file, dropping (and logging) those past its bound.
func (r *Recorder) spool(recs []Record) {
	if len(recs) == 0 {
		return
	}
	r.spoolMu.Lock()
	defer r.spoolMu.Unlock()
	if err := os.MkdirAll(r.SpoolDir, 0o700); err != nil {
		r.logf("gateway: dropped %d request records: spool: %v", len(recs), err)
		return
	}
	f, err := os.OpenFile(r.spoolPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		r.logf("gateway: dropped %d request records: spool: %v", len(recs), err)
		return
	}
	defer func() { _ = f.Close() }()
	size := int64(0)
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	var buf bytes.Buffer
	dropped := 0
	for _, rec := range recs {
		line, err := json.Marshal(rec)
		if err != nil || size+int64(buf.Len()+len(line)+1) > r.spoolMax() {
			dropped++
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		r.logf("gateway: spool write: %v", err)
	}
	if dropped > 0 {
		r.logf("gateway: request spool is full (%d bytes): dropped %d request records", r.spoolMax(), dropped)
	}
}

// replay writes the spooled records, in chunks, and removes each written chunk from the spool.
// It returns an error if the database still refuses, leaving the rest spooled.
func (r *Recorder) replay(ctx context.Context) error {
	r.spoolMu.Lock()
	data, err := os.ReadFile(r.spoolPath())
	r.spoolMu.Unlock()
	if errors.Is(err, os.ErrNotExist) || err == nil && len(data) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
		lines = lines[:n-1]
	}
	done := 0 // lines written (or unreadable and skipped)
	var werr error
	for done < len(lines) {
		end := min(done+replayChunk, len(lines))
		var recs []Record
		for _, line := range lines[done:end] {
			var rec Record
			if err := json.Unmarshal(line, &rec); err != nil {
				r.logf("gateway: dropped an unreadable spooled request record")
				continue
			}
			recs = append(recs, rec)
		}
		if len(recs) > 0 {
			dropped, err := r.Store.Write(ctx, recs)
			if err != nil {
				werr = err
				break
			}
			if dropped > 0 {
				r.logf("gateway: dropped %d spooled request records the database refused", dropped)
			}
		}
		done = end
	}
	if done > 0 {
		r.spoolMu.Lock()
		defer r.spoolMu.Unlock()
		// Keep what was not written, and whatever was spooled while this replay ran.
		cur, err := os.ReadFile(r.spoolPath())
		if err != nil {
			return errors.Join(werr, err)
		}
		rest := append(bytes.Join(lines[done:], nil), cur[min(len(data), len(cur)):]...)
		tmp := r.spoolPath() + ".tmp"
		if err := os.WriteFile(tmp, rest, 0o600); err != nil {
			return errors.Join(werr, err)
		}
		if err := os.Rename(tmp, r.spoolPath()); err != nil {
			return errors.Join(werr, err)
		}
		if werr == nil {
			r.logf("gateway: replayed %d spooled request records", done)
		}
	}
	return werr
}

// DBStore writes records to gateway_requests, each login's newest quota headers and status to
// gateway_login_state, and the quota windows those headers report to usage_readings (source
// gateway), as the database owner.
type DBStore struct {
	DB   *pgxpool.Pool
	Logf func(format string, args ...any)

	fallbackLogged [len(fallbacks)]atomic.Bool
}

// legacyRequestColumns are gateway_requests' columns before client sessions were kept: what a
// gateway that predates them writes, and what this one falls back to against a schema that does
// not have them yet (the server not yet migrated), so no request goes uncounted meanwhile.
const legacyRequestColumns = `account_id, run_id, credential_id, host, provider, login_id, model, path,
	status, error_type, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, reasoning_tokens, bytes_up, bytes_down,
	started_at, ttfb_ms, duration_ms`

// sessionRequestColumns are gateway_requests' columns with client sessions and before generation
// kinds: what the gateway released with sessions writes, and what this one falls back to against
// that schema.
const sessionRequestColumns = legacyRequestColumns + `, client_session, client_session_state`

// genRequestColumns are gateway_requests' columns with generation_kind and before bot attribution.
const genRequestColumns = sessionRequestColumns + `, generation_kind`

// botRequestColumns are gateway_requests' columns with bot attribution and before cache writes were
// split by TTL.
const botRequestColumns = genRequestColumns + `, bot_id, bot_turn_id, routine_id`

const requestColumns = botRequestColumns + `, cache_write_5m_tokens, cache_write_1h_tokens`

// legacyArgCount, sessionArgCount, genArgCount, botArgCount and requestArgCount are how many of
// requestArgs' values each column list takes; insertFailover numbers the second row's placeholders
// after them.
const (
	legacyArgCount  = 20
	sessionArgCount = 22
	genArgCount     = 23
	botArgCount     = 26
	requestArgCount = 28
)

// requestValues lists placeholders for the first n of requestArgs' values, numbered from from+1,
// so a statement can carry two rows' arguments (insertFailover).
func requestValues(from, n int) string {
	casts := map[int]string{2: "uuid", 3: "uuid", 6: "uuid", 24: "uuid", 25: "uuid", 26: "uuid"}
	parts := make([]string, n)
	for i := range n {
		if c := casts[i+1]; c != "" {
			parts[i] = fmt.Sprintf("nullif($%d, '')::%s", from+i+1, c)
			continue
		}
		parts[i] = fmt.Sprintf("$%d", from+i+1)
	}
	return strings.Join(parts, ", ")
}

// inserts are the two statements a column list writes with: one request, and a request with the
// attempt it failed over from (written first; the request's failover_from names it).
type inserts struct {
	request, failover string
	args              int
}

func newInserts(cols string, n int) inserts {
	return inserts{
		request: `INSERT INTO gateway_requests (` + cols + `) VALUES (` + requestValues(0, n) + `)`,
		failover: `WITH f AS (INSERT INTO gateway_requests (` + cols + `) VALUES (` + requestValues(0, n) + `) RETURNING id)
	INSERT INTO gateway_requests (` + cols + `, failover_from) SELECT ` + requestValues(n, n) + `, f.id FROM f`,
		args: n,
	}
}

var (
	currentInserts = newInserts(requestColumns, requestArgCount)
	botInserts     = newInserts(botRequestColumns, botArgCount)
	genInserts     = newInserts(genRequestColumns, genArgCount)
	sessionInserts = newInserts(sessionRequestColumns, sessionArgCount)
	legacyInserts  = newInserts(legacyRequestColumns, legacyArgCount)
)

// insertStatement writes rec, and the attempt it failed over from if any.
func (in inserts) insertStatement(rec Record) statement {
	if rec.FailoverFrom == nil {
		return statement{in.request, requestArgs(rec)[:in.args]}
	}
	return statement{in.failover, append(requestArgs(*rec.FailoverFrom)[:in.args], requestArgs(rec)[:in.args]...)}
}

// attempts is recs with each failed-over attempt beside the request that retried it.
func attempts(recs []Record) []Record {
	out := make([]Record, 0, len(recs))
	for _, rec := range recs {
		if rec.FailoverFrom != nil {
			out = append(out, *rec.FailoverFrom)
		}
		out = append(out, rec)
	}
	return out
}

// upsertLoginState keeps the newest state: a replayed older record never overwrites it, and a
// response with no quota headers keeps the last ones. Merge windows under
// the row lock so a partial write cannot erase a concurrent observation.
const upsertLoginState = `INSERT INTO gateway_login_state AS old (login_id, account_id, last_status, last_headers, last_seen_at, headers_at, quota_windows, updated_at)
 VALUES ($1::uuid,$2,$3,$4,$5,CASE WHEN $4::jsonb <> '{}' THEN $6::timestamptz END,$7,now())
 ON CONFLICT (login_id) DO UPDATE SET
 last_status = CASE WHEN old.last_seen_at > EXCLUDED.last_seen_at THEN old.last_status ELSE EXCLUDED.last_status END,
 last_seen_at = greatest(old.last_seen_at,EXCLUDED.last_seen_at),
 last_headers = CASE WHEN EXCLUDED.headers_at IS NULL OR
    (old.last_headers <> '{}' AND coalesce(old.headers_at,old.last_seen_at) > EXCLUDED.headers_at) THEN old.last_headers ELSE EXCLUDED.last_headers END,
 headers_at = greatest(EXCLUDED.headers_at,old.headers_at,
    CASE WHEN old.last_headers <> '{}' AND old.headers_at IS NULL THEN old.last_seen_at END),
 quota_windows = (
    SELECT coalesce(jsonb_object_agg(id, reading), '{}'::jsonb)
    FROM (
       SELECT DISTINCT ON (id) id, reading
       FROM (
          SELECT * FROM jsonb_each(gateway_quota_windows(old))
          UNION ALL
          SELECT * FROM jsonb_each(EXCLUDED.quota_windows)
       ) observations(id, reading)
       ORDER BY id, (reading->>'at')::timestamptz DESC, (reading->>'used')::double precision DESC
    ) newest
 ),
 updated_at = now()`

// ensureUsageAccount makes the plan login a reading needs (usage_readings' foreign key), named as
// hosts name it (the broker login is the email usage names it by). A login hosts already read is
// left as it is.
const ensureUsageAccount = `INSERT INTO usage_accounts (provider, account, label, plan, first_seen, last_seen)
	SELECT l.provider, l.login, l.login, $2, $3, $3 FROM broker_provider_logins l WHERE l.id = $1::uuid
	ON CONFLICT (provider, account) DO NOTHING`

// recordReading keeps a window's readings as runs, as hosts' readings are (fleet.recordWindow):
// the same value seen later extends the newest run, a new value (or reset) starts the next, and a
// reading no newer than the newest run, such as a replayed spooled record, changes nothing.
const recordReading = `WITH l AS (SELECT provider, login FROM broker_provider_logins WHERE id = $1::uuid),
	cur AS (
		SELECT r.provider, r.account, r.window_id, r.first_observed, r.last_observed, r.used_pct, r.resets_at
		FROM usage_readings r JOIN l ON r.provider = l.provider AND r.account = l.login
		WHERE r.window_id = $2::text ORDER BY r.first_observed DESC LIMIT 1),
	ext AS (
		UPDATE usage_readings r SET last_observed = $6::timestamptz, observations = r.observations + 1,
			resets_at = $5::timestamptz, window_seconds = coalesce($3::integer, r.window_seconds)
		FROM cur
		WHERE r.provider = cur.provider AND r.account = cur.account AND r.window_id = cur.window_id
			AND r.first_observed = cur.first_observed AND $6::timestamptz > cur.last_observed
			AND cur.used_pct = $4::double precision
			AND (cur.resets_at IS NOT DISTINCT FROM $5::timestamptz OR $4::double precision = 0) -- at 0% a moving reset is a window not yet started
		RETURNING 1)
	INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed, source)
	SELECT l.provider, l.login, $2::text, $3::integer, $4::double precision, $5::timestamptz, $6::timestamptz, $6::timestamptz, 'gateway' FROM l
	WHERE NOT EXISTS (SELECT 1 FROM ext) AND NOT EXISTS (SELECT 1 FROM cur WHERE cur.last_observed >= $6::timestamptz)
	ON CONFLICT DO NOTHING`

type statement struct {
	sql  string
	args []any
}

// loginStatements write a login's newest record: its state, and the quota windows it reports.
func loginStatements(rec Record) []statement {
	out := []statement{{upsertLoginState, loginStateArgs(rec)}}
	windows := quotaWindows(rec.Provider, rec.Quota)
	// A five-hour header alone also needs a plan identity for plan_windows.
	if len(windows) == 0 && (rec.Provider != "claude" || rec.Quota["anthropic-ratelimit-unified-5h-utilization"] == "") {
		return out
	}
	seen := observedAt(rec)
	out = append(out, statement{ensureUsageAccount, []any{rec.LoginID, rec.Quota["x-codex-plan-type"], seen}})
	for _, w := range windows {
		out = append(out, statement{recordReading, []any{rec.LoginID, w.ID, w.Seconds, w.UsedPct, w.ResetsAt, seen}})
	}
	return out
}

func requestArgs(rec Record) []any {
	nonNeg := func(n int64) int64 { return max(n, 0) }
	args := []any{rec.AccountID, rec.RunID, rec.CredentialID, rec.Host, rec.Provider, rec.LoginID, rec.Model, rec.Path,
		rec.Status, rec.ErrorType, nonNeg(rec.InputTokens), nonNeg(rec.CacheWriteTokens), nonNeg(rec.CacheReadTokens),
		nonNeg(rec.OutputTokens), nonNeg(rec.ReasoningTokens), nonNeg(rec.BytesUp), nonNeg(rec.BytesDown), rec.StartedAt,
		rec.TTFB, rec.Duration}
	session, state, kind := evidence(rec)
	return append(args, session, state, kind, rec.BotID, rec.BotTurnID, rec.RoutineID,
		nonNeg(rec.CacheWrite5mTokens), nonNeg(rec.CacheWrite1hTokens))
}

// evidence is rec's client_session, client_session_state and generation_kind, consistent with
// one another as gateway_requests' constraint wants: an agent kind only with its native session, a
// checkpoint only with none, and anything else a record carries as a kind (one built by hand, or a
// spool line someone edited) unclassified, with no session kept.
//
// Only a run's Cloud Code generation call (classifyGeneration's scope) can carry a kind: on any
// other record (a run-less token's, another provider's, another path's) a kind is ignored and
// stored as unrecorded, so nothing can label it an agent call or a checkpoint.
func evidence(rec Record) (session, state, kind string) {
	session, state = sessionID(rec), sessionState(rec)
	if rec.Generation == "" || !generationScope(rec) {
		return session, state, "unrecorded"
	}
	switch rec.Generation {
	case GenerationAgent:
		if state == SessionUUID {
			return session, state, GenerationAgent
		}
	case GenerationCheckpoint:
		if state == SessionAbsent {
			return "", state, GenerationCheckpoint
		}
	}
	return "", SessionMalformed, GenerationUnclassified
}

// generationScope says whether rec is a run's Cloud Code generation call, the only record a
// generation kind may be stored on (gateway_requests_generation_kind checks the same).
func generationScope(rec Record) bool {
	return rec.RunID != "" && rec.Provider == antigravity && rec.Path == googleGenerationPath
}

// sessionState is rec's client_session_state: unrecorded when it has none (a record no session was
// read for, or one an older gateway spooled), and never a session id without its uuid state.
func sessionState(rec Record) string {
	switch rec.ClientSessionState {
	case SessionAbsent, SessionMalformed, SessionConflicting:
		return rec.ClientSessionState
	case SessionUUID:
		if sessionUUID.MatchString(rec.ClientSession) {
			return SessionUUID
		}
		return SessionMalformed
	}
	return "unrecorded"
}

// sessionID is rec's client_session: its session id only in the uuid state, so a record built by
// hand (or replayed from a spool file someone edited) never stores other text there.
func sessionID(rec Record) string {
	if sessionState(rec) == SessionUUID {
		return strings.ToLower(rec.ClientSession)
	}
	return ""
}

// Keep the latest status, raw headers and observation of each window.
// They can all come from different requests. Write newer observations
// first so recordReading also ignores older values in overlapping sets.
func latestPerLogin(recs []Record) []Record {
	type key struct{ login, field string }
	latest := map[key]int{}
	for i, rec := range recs {
		if rec.LoginID == "" || rec.Status == 0 {
			continue
		}
		keep := func(field string, stamp func(Record) time.Time) {
			k := key{rec.LoginID, field}
			if j, ok := latest[k]; !ok || !stamp(rec).Before(stamp(recs[j])) {
				latest[k] = i
			}
		}
		keep("status", endedAt)
		if len(rec.Quota) > 0 {
			keep("headers", observedAt)
			if rec.Provider == subbroker.Claude {
				// Include the header-only short window, skipping malformed values.
				for id := range subbroker.ObserveWindows(rec.Provider, rec.Quota, observedAt(rec)) {
					keep(id, observedAt)
				}
			} else {
				for _, w := range quotaWindows(rec.Provider, rec.Quota) {
					keep(w.ID, observedAt)
				}
			}
		}
	}
	selected := make([]bool, len(recs))
	for _, i := range latest {
		selected[i] = true
	}
	out := make([]Record, 0, len(latest))
	for i, keep := range selected {
		if keep {
			out = append(out, recs[i])
		}
	}
	slices.SortStableFunc(out, func(a, b Record) int {
		if a.LoginID != b.LoginID {
			return strings.Compare(a.LoginID, b.LoginID)
		}
		return observedAt(b).Compare(observedAt(a))
	})
	return out
}

func loginStateArgs(rec Record) []any {
	quota := rec.Quota
	if quota == nil {
		quota = map[string]string{}
	}
	at := observedAt(rec)
	return []any{rec.LoginID, rec.AccountID, rec.Status, quota, endedAt(rec), at, subbroker.ObserveWindows(rec.Provider, quota, at)}
}

func endedAt(rec Record) time.Time {
	if rec.Duration != nil {
		return rec.StartedAt.Add(time.Duration(*rec.Duration) * time.Millisecond)
	}
	return rec.StartedAt
}

// Older spool records have only the time to first byte, measured in milliseconds.
func observedAt(rec Record) time.Time {
	at := rec.QuotaAt
	if at.IsZero() {
		at = rec.StartedAt
		if rec.TTFB != nil {
			at = at.Add(time.Duration(*rec.TTFB) * time.Millisecond)
		}
	}
	return at.UTC().Truncate(time.Microsecond) // match Postgres timestamptz precision
}

// refused: the database refuses this row as it is (a constraint), so retrying cannot help.
func refused(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && strings.HasPrefix(pg.Code, "23")
}

// fallbacks are what Write falls back to when the schema lacks a column (its name's start), newest
// first: the insert without it and every newer one, and what to log. A schema lacks the columns of
// every migration after its last, so the earliest one it reports missing decides.
var fallbacks = [...]struct {
	column string
	in     inserts
	log    string
}{
	{"cache_write_5m_tokens", botInserts, "no cache_write_5m_tokens column yet; writing requests without cache writes by TTL until it does"},
	{"bot_id", genInserts, "no bot_id column yet; writing requests without bot attribution until it does"},
	{"generation_kind", sessionInserts, "no generation_kind column yet; writing requests without it until it does"},
	{"client_session", legacyInserts, "no client session columns yet; writing requests without them until it does"},
}

// Write writes recs with every column the schema has. The server and the gateway deploy
// separately, so against a schema without the newest columns it writes the accounting without them
// (fallbacks), each logged once, rather than holding every record back. It tries the full columns
// again with every batch, so it uses them as soon as the server adds them.
func (s *DBStore) Write(ctx context.Context, recs []Record) (int, error) {
	dropped, err := s.write(ctx, recs, currentInserts)
	for i := range fallbacks {
		if f := &fallbacks[i]; missingColumn(err, f.column) {
			if s.fallbackLogged[i].CompareAndSwap(false, true) {
				s.logf("gateway: gateway_requests has %s", f.log)
			}
			dropped, err = s.write(ctx, recs, f.in)
		}
	}
	return dropped, err
}

// missingColumn says whether err is the database not knowing a column whose name starts with col.
func missingColumn(err error, col string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42703" && strings.Contains(pg.Message, `"`+col)
}

func (s *DBStore) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (s *DBStore) write(ctx context.Context, recs []Record, in inserts) (int, error) {
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		for _, rec := range recs {
			st := in.insertStatement(rec)
			b.Queue(st.sql, st.args...)
		}
		for _, rec := range latestPerLogin(attempts(recs)) {
			for _, st := range loginStatements(rec) {
				b.Queue(st.sql, st.args...)
			}
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err == nil || !refused(err) {
		return 0, err
	}
	// Some row is refused: write row by row, each under a savepoint, and drop the refused ones.
	dropped := 0
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		dropped = 0
		each := func(sql string, args []any) (bool, error) {
			err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
				_, err := sp.Exec(ctx, sql, args...)
				return err
			})
			if refused(err) {
				return false, nil
			}
			return err == nil, err
		}
		for _, rec := range recs {
			st := in.insertStatement(rec)
			ok, err := each(st.sql, st.args)
			if err != nil {
				return err
			}
			if !ok {
				dropped++
			}
		}
		for _, rec := range latestPerLogin(attempts(recs)) {
			for _, st := range loginStatements(rec) {
				if _, err := each(st.sql, st.args); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return dropped, err
}
