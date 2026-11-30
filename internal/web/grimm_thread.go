package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/grimm"
)

const (
	grimmThreadDefaultTurns = 12
	grimmThreadMaxTurns     = 50
	grimmThreadMaxRows      = 300
)

type threadCursor struct {
	At     time.Time `json:"a"`
	ItemID string    `json:"i"`
}

func encodeThreadCursor(at time.Time, itemID string) string {
	if at.IsZero() || itemID == "" {
		return ""
	}
	b, err := json.Marshal(threadCursor{At: at.UTC(), ItemID: itemID})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeThreadCursor(s string) (time.Time, string, bool) {
	if s == "" {
		return time.Time{}, "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", false
	}
	var c threadCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return time.Time{}, "", false
	}
	if c.At.IsZero() || c.ItemID == "" {
		return time.Time{}, "", false
	}
	return c.At.UTC(), c.ItemID, true
}

type grimmThreadRow struct {
	raw        json.RawMessage
	itemID     string
	at         time.Time
	msg        int64
	epoch, seq int
	kind, body string
}

type grimmThreadPageResult struct {
	rows      []grimmThreadRow // chronological ASC
	more      bool
	before    string
	moreAfter bool
}

// sliceTurnAlignedBackward slices rows fetched in DESC order (up to maxRows+1 rows) back to the
// start of the turns-th human turn, capped at maxRows rows. When the row cap is reached before
// turns human turns, it cuts at the oldest human row inside maxRows so turns, "Worked" groups and
// workflow attachment merges never split across pages; if no human row exists within maxRows, it
// falls back to maxRows rows so pagination always makes forward progress.
// Returns rows in chronological ASC order and whether older rows exist.
func sliceTurnAlignedBackward(desc []grimmThreadRow, turns, maxRows int) ([]grimmThreadRow, bool) {
	if len(desc) == 0 {
		return nil, false
	}
	limit := min(len(desc), maxRows)
	humanCount := 0
	lastHumanIdx := -1
	cut := -1
	for i := 0; i < limit; i++ {
		if desc[i].kind == "human" {
			humanCount++
			lastHumanIdx = i
			if humanCount >= turns {
				cut = i + 1
				break
			}
		}
	}
	if cut < 0 {
		if len(desc) <= maxRows {
			cut = len(desc)
		} else if lastHumanIdx >= 0 {
			cut = lastHumanIdx + 1
		} else {
			cut = maxRows
		}
	}
	more := cut < len(desc)
	out := make([]grimmThreadRow, cut)
	copy(out, desc[:cut])
	slices.Reverse(out)
	return out, more
}

// sliceTurnAlignedForward slices rows fetched in ASC order (up to maxRows+1 rows) forward through
// turns human turns, cutting right before the (turns+1)-th human row so the window ends cleanly at
// a turn boundary. Returns rows in chronological ASC order and whether newer rows exist.
func sliceTurnAlignedForward(asc []grimmThreadRow, turns, maxRows int) ([]grimmThreadRow, bool) {
	if len(asc) == 0 {
		return nil, false
	}
	limit := min(len(asc), maxRows)
	humanCount := 0
	lastHumanIdx := -1
	cut := -1
	for i := 0; i < limit; i++ {
		if asc[i].kind == "human" {
			humanCount++
			if humanCount > turns {
				cut = i
				break
			}
			lastHumanIdx = i
		}
	}
	if cut < 0 {
		if len(asc) <= maxRows {
			cut = len(asc)
		} else if lastHumanIdx > 0 {
			cut = lastHumanIdx
		} else {
			cut = maxRows
		}
	}
	moreAfter := cut < len(asc)
	out := make([]grimmThreadRow, cut)
	copy(out, asc[:cut])
	return out, moreAfter
}

func scanGrimmThreadRows(rows pgx.Rows) ([]grimmThreadRow, error) {
	defer rows.Close()
	var out []grimmThreadRow
	for rows.Next() {
		var r grimmThreadRow
		if err := rows.Scan(&r.raw, &r.itemID, &r.at, &r.msg, &r.epoch, &r.seq, &r.kind, &r.body); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// readGrimmThreadPage reads one turn-aligned page of grimm_thread for sessionID, either the newest
// page (when hasBefore is false) or the page strictly before (beforeAt, beforeID).
func readGrimmThreadPage(ctx context.Context, p *pgxpool.Pool, sessionID string, hasBefore bool, beforeAt time.Time, beforeID string, turns, maxRows int) (grimmThreadPageResult, error) {
	var rows pgx.Rows
	var err error
	if hasBefore {
		rows, err = p.Query(ctx,
			`SELECT to_jsonb(t), t.item_id, t.at, coalesce(t.message_id, 0), coalesce(t.epoch, 0), coalesce(t.seq, 0), t.kind, t.body
			 FROM grimm_thread t
			 WHERE t.session_id = $1 AND (t.at, t.item_id) < ($2::timestamptz, $3)
			 ORDER BY t.at DESC, t.item_id DESC
			 LIMIT $4`,
			sessionID, beforeAt, beforeID, maxRows+1)
	} else {
		rows, err = p.Query(ctx,
			`SELECT to_jsonb(t), t.item_id, t.at, coalesce(t.message_id, 0), coalesce(t.epoch, 0), coalesce(t.seq, 0), t.kind, t.body
			 FROM grimm_thread t
			 WHERE t.session_id = $1
			 ORDER BY t.at DESC, t.item_id DESC
			 LIMIT $2`,
			sessionID, maxRows+1)
	}
	if err != nil {
		return grimmThreadPageResult{}, err
	}
	desc, err := scanGrimmThreadRows(rows)
	if err != nil {
		return grimmThreadPageResult{}, err
	}
	page, more := sliceTurnAlignedBackward(desc, turns, maxRows)
	before := ""
	if more && len(page) > 0 {
		before = encodeThreadCursor(page[0].at, page[0].itemID)
	}
	return grimmThreadPageResult{rows: page, more: more, before: before}, nil
}

// readGrimmThreadAround reads one turn-aligned page ending at aroundItemID plus one turn-aligned
// page immediately after it. Returns pgx.ErrNoRows if aroundItemID does not exist in the session.
func readGrimmThreadAround(ctx context.Context, p *pgxpool.Pool, sessionID, aroundItemID string, turns, maxRows int) (grimmThreadPageResult, error) {
	var targetAt time.Time
	var targetID string
	if err := p.QueryRow(ctx,
		`SELECT t.at, t.item_id FROM grimm_thread t WHERE t.session_id = $1 AND t.item_id = $2`,
		sessionID, aroundItemID).Scan(&targetAt, &targetID); err != nil {
		return grimmThreadPageResult{}, err
	}

	bRows, err := p.Query(ctx,
		`SELECT to_jsonb(t), t.item_id, t.at, coalesce(t.message_id, 0), coalesce(t.epoch, 0), coalesce(t.seq, 0), t.kind, t.body
		 FROM grimm_thread t
		 WHERE t.session_id = $1 AND (t.at, t.item_id) <= ($2::timestamptz, $3)
		 ORDER BY t.at DESC, t.item_id DESC
		 LIMIT $4`,
		sessionID, targetAt, targetID, maxRows+1)
	if err != nil {
		return grimmThreadPageResult{}, err
	}
	desc, err := scanGrimmThreadRows(bRows)
	if err != nil {
		return grimmThreadPageResult{}, err
	}
	older, more := sliceTurnAlignedBackward(desc, turns, maxRows)

	aRows, err := p.Query(ctx,
		`SELECT to_jsonb(t), t.item_id, t.at, coalesce(t.message_id, 0), coalesce(t.epoch, 0), coalesce(t.seq, 0), t.kind, t.body
		 FROM grimm_thread t
		 WHERE t.session_id = $1 AND (t.at, t.item_id) > ($2::timestamptz, $3)
		 ORDER BY t.at ASC, t.item_id ASC
		 LIMIT $4`,
		sessionID, targetAt, targetID, maxRows+1)
	if err != nil {
		return grimmThreadPageResult{}, err
	}
	asc, err := scanGrimmThreadRows(aRows)
	if err != nil {
		return grimmThreadPageResult{}, err
	}
	newer, moreAfter := sliceTurnAlignedForward(asc, turns, maxRows)

	combined := make([]grimmThreadRow, 0, len(older)+len(newer))
	combined = append(combined, older...)
	combined = append(combined, newer...)

	before := ""
	if more && len(combined) > 0 {
		before = encodeThreadCursor(combined[0].at, combined[0].itemID)
	}
	return grimmThreadPageResult{
		rows:      combined,
		more:      more,
		before:    before,
		moreAfter: moreAfter,
	}, nil
}

// grimmThread is GET /api/grimm/sessions/{id}/thread?before=<opaque>&limit=<n> (or ?around=<item_id>).
// Reads through the viewer's read-only RLS-enforced pool and trims long fields with trimEntry.
func (a *app) grimmThread(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		if !grimm.ValidID(id) {
			http.NotFound(w, r)
			return
		}
		var exists bool
		if err := v.pool.QueryRow(ctx, `SELECT true FROM grimm_sessions WHERE id = $1`, id).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.NotFound(w, r)
				return
			}
			grimmError(w, err)
			return
		}

		q := r.URL.Query()
		beforeStr := strings.TrimSpace(q.Get("before"))
		aroundStr := strings.TrimSpace(q.Get("around"))
		limitStr := strings.TrimSpace(q.Get("limit"))

		if beforeStr != "" && aroundStr != "" {
			grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "before and around cannot be combined"})
			return
		}
		turns := grimmThreadDefaultTurns
		if limitStr != "" {
			n, err := strconv.Atoi(limitStr)
			if err != nil || n < 1 {
				grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "invalid limit"})
				return
			}
			turns = min(n, grimmThreadMaxTurns)
		}

		var res grimmThreadPageResult
		var err error
		if aroundStr != "" {
			res, err = readGrimmThreadAround(ctx, v.pool, id, aroundStr, turns, grimmThreadMaxRows)
			if errors.Is(err, pgx.ErrNoRows) {
				http.NotFound(w, r)
				return
			}
		} else {
			var beforeAt time.Time
			var beforeID string
			hasBefore := false
			if beforeStr != "" {
				var ok bool
				beforeAt, beforeID, ok = decodeThreadCursor(beforeStr)
				if !ok {
					grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "invalid before cursor"})
					return
				}
				hasBefore = true
			}
			res, err = readGrimmThreadPage(ctx, v.pool, id, hasBefore, beforeAt, beforeID, turns, grimmThreadMaxRows)
		}
		if err != nil {
			grimmError(w, err)
			return
		}

		items := make([]json.RawMessage, 0, len(res.rows))
		for _, row := range res.rows {
			items = append(items, trimEntry(row.raw))
		}
		w.Header().Set("Cache-Control", "no-store")
		payload := map[string]any{
			"items":  items,
			"more":   res.more,
			"before": res.before,
		}
		if aroundStr != "" {
			payload["more_after"] = res.moreAfter
		}
		writeJSONStatus(w, http.StatusOK, payload)
	}
}
