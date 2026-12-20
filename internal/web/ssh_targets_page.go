package web

import (
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

//go:embed ssh_targets.html
var sshTargetsHTML string

//go:embed dist/ssh_targets.js
var sshTargetsJS []byte

var (
	sshTargetsTmpl = template.Must(template.New("ssh-targets").Funcs(localFuncs).
			Funcs(template.FuncMap{"short": short, "deref": derefTime, "sessionText": sessionText}).Parse(sshTargetsHTML + layoutHTML))
	sshTargetsScript = asset("ssh_targets.js", "text/javascript; charset=utf-8", sshTargetsJS)
)

// The SSH targets page (/ssh-targets, linked from Account): the owner's targets for V2 SSH access
// (README, SSH access (V2)), each pinned host key by its fingerprint and what removing it would
// end, the targets removed, and whether the broker's SSH user CA is configured, from the sealed
// root's presence alone. It reads with the account's read-only SQL role, as /api/sql would;
// ssh_targets.js reviews and registers through POST /api/ssh-targets/review and /api/ssh-targets
// and removes through DELETE /api/ssh-targets/{id}. Nothing here connects to or looks up a target.

// sshTargetRow is one target as the page lists it: never a key comment or a grant's command.
type sshTargetRow struct {
	ID, Name, Address, Login, Principal, CreatedBy string
	Port                                           int
	HostKeys                                       []secretbroker.SSHHostKeyReview
	MaxSessionSeconds                              int64
	CreatedAt                                      time.Time
	DisabledAt                                     *time.Time
	LiveGrants, LiveGrantRuns, OpenSessions        int
}

// sshTargetsSQL is the account's live targets, with what removing each would end.
const sshTargetsSQL = `SELECT t.id::text, t.name, t.address, t.port, t.login, t.principal, t.host_keys,
		extract(epoch FROM t.max_session)::bigint, t.created_by, t.created_at, t.disabled_at,
		(SELECT count(*) FROM ssh_grant_status g WHERE g.target_id = t.id AND g.state = 'live'),
		(SELECT count(DISTINCT g.run_id) FROM ssh_grant_status g WHERE g.target_id = t.id AND g.state = 'live'),
		(SELECT count(*) FROM ssh_sessions s WHERE s.target_id = t.id AND s.ended_at IS NULL)
	FROM ssh_targets t WHERE t.disabled_at IS NULL ORDER BY t.name, t.created_at`

// sshRemovedTargetsSQL is the 20 latest removed targets: their grants were revoked on removal, so it counts none.
const sshRemovedTargetsSQL = `SELECT t.id::text, t.name, t.address, t.port, t.login, t.principal, t.host_keys,
		extract(epoch FROM t.max_session)::bigint, t.created_by, t.created_at, t.disabled_at, 0, 0,
		(SELECT count(*) FROM ssh_sessions s WHERE s.target_id = t.id AND s.ended_at IS NULL)
	FROM ssh_targets t WHERE t.disabled_at IS NOT NULL ORDER BY t.disabled_at DESC, t.name LIMIT 20`

// sshCASQL is whether the account's broker holds a sealed SSH user CA root: its times only,
// never its sealed bytes.
const sshCASQL = `SELECT created_at, updated_at FROM secret_broker_roots WHERE name = '` + secretbroker.SSHCARoot + `'`

// sessionText is a target's longest session, briefly: 45s, 30m, 1h, 1h 30m.
func sessionText(secs int64) string {
	d := time.Duration(secs) * time.Second
	h, m, s := int64(d/time.Hour), int64(d%time.Hour/time.Minute), int64(d%time.Minute/time.Second)
	out := ""
	if h > 0 {
		out = strconv.FormatInt(h, 10) + "h"
	}
	if m > 0 {
		if out != "" {
			out += " "
		}
		out += strconv.FormatInt(m, 10) + "m"
	}
	if s > 0 || out == "" {
		if out != "" {
			out += " "
		}
		out += strconv.FormatInt(s, 10) + "s"
	}
	return out
}

func readSSHTargets(r *http.Request, v viewer, query string) ([]sshTargetRow, error) {
	rows, err := v.pool.Query(r.Context(), query)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (sshTargetRow, error) {
		var t sshTargetRow
		var keys []string
		err := row.Scan(&t.ID, &t.Name, &t.Address, &t.Port, &t.Login, &t.Principal, &keys, &t.MaxSessionSeconds, &t.CreatedBy,
			&t.CreatedAt, &t.DisabledAt, &t.LiveGrants, &t.LiveGrantRuns, &t.OpenSessions)
		for _, k := range keys {
			t.HostKeys = append(t.HostKeys, secretbroker.HostKeyReview(k))
		}
		return t, err
	})
}

func sshTargetsPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fail := func(err error) {
			log.Printf("ssh targets page: %v", err)
			http.Error(w, "could not read SSH targets", http.StatusInternalServerError)
		}
		live, err := readSSHTargets(r, v, sshTargetsSQL)
		if err != nil {
			fail(err)
			return
		}
		removed, err := readSSHTargets(r, v, sshRemovedTargetsSQL)
		if err != nil {
			fail(err)
			return
		}
		var caCreated, caUpdated time.Time
		caConfigured := true
		if err := v.pool.QueryRow(r.Context(), sshCASQL).Scan(&caCreated, &caUpdated); errors.Is(err, pgx.ErrNoRows) {
			caConfigured = false
		} else if err != nil {
			fail(err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := sshTargetsTmpl.ExecuteTemplate(w, "ssh-targets", map[string]any{
			"Version": cfg.Version, "Now": cfg.Now(), "Targets": live, "Removed": removed,
			"CAConfigured": caConfigured, "CAUpdated": caUpdated, "CARoot": secretbroker.SSHCARoot,
		}); err != nil {
			http.Error(w, "could not show SSH targets", http.StatusInternalServerError)
		}
	}
}
