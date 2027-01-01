// Package whatsnew holds Intelligence's release notes: what each user-visible feature is and a demo
// of it. Each is a file of its own, entries/<id>.json (the older ones are together
// in entries.json), with its demo in media/, all built into the binary, and the server syncs them
// into each account's notices (kind release_note) when it starts, so they read with SQL like all other state. When the
// account saw one is its read_at, written through POST /api/whats-new/seen.
//
// Every change that ships a feature people can see adds an entries/<id>.json.
package whatsnew

import (
	"context"
	"embed"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/whatsnew/notes"
)

type Entry = notes.Entry

// all: also takes in a file whose name starts with a dot or underscore, so a misnamed note is
// refused, not left out unseen.
//
//go:embed entries.json all:entries
var entriesFS embed.FS

// Media holds each entry's demo, under media/.
//
//go:embed media
var Media embed.FS

const MediaURL = "/whats-new/media/"

// Entries is every release note this build ships, in notes.Load's order.
func Entries() ([]Entry, error) { return notes.Load(entriesFS) }

// MediaType is the content type of a demo file, or "" for a kind a page cannot show.
func MediaType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".gif":
		return "image/gif"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	}
	return ""
}

// synced is a note as notices has it.
type synced struct {
	Note     string `json:"note"`
	Released string `json:"released_on,omitempty"`
	Title    string `json:"title"`
	Summary  string `json:"summary"`
	MediaURL string `json:"media_url"`
	MediaAlt string `json:"media_alt"`
	Position int    `json:"position"`
}

// Sync makes the release notes of every account hold exactly entries: it adds the new, changes the edited and
// removes the gone (and with them when they were seen), in one transaction. A new one is published now,
// the same time for all of one Sync; nothing here ever changes it.
func Sync(ctx context.Context, p *pgxpool.Pool, entries []Entry) error {
	return pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		if err := Give(ctx, tx, 0, entries); err != nil {
			return err
		}
		ids := make([]string, len(entries))
		for i, e := range entries {
			ids[i] = e.ID
		}
		_, err := tx.Exec(ctx, "DELETE FROM notices WHERE kind = 'release_note' AND NOT (data->>'note' = ANY ($1))", ids)
		return err
	})
}

// Give writes entries for account, a new one, or for every account when it is 0. An account gets a note with the
// time it was published here, also when that was before the account.
func Give(ctx context.Context, tx pgx.Tx, account int64, entries []Entry) error {
	notes := make([]synced, len(entries))
	for i, e := range entries {
		if _, err := time.Parse(time.DateOnly, e.Released); err != nil && e.Released != "" {
			return fmt.Errorf("entry %s: released %q is not YYYY-MM-DD", e.ID, e.Released)
		}
		notes[i] = synced{Note: e.ID, Released: e.Released, Title: e.Title, Summary: e.Summary, MediaAlt: e.MediaAlt, Position: i}
		if e.Media != "" {
			notes[i].MediaURL = MediaURL + e.Media
		}
	}
	_, err := tx.Exec(ctx, `WITH published AS (SELECT data->>'note' AS note, min(created_at) AS at FROM notices WHERE kind = 'release_note' GROUP BY 1)
		INSERT INTO notices AS n (account_id, kind, dedupe_key, status, title, body, created_at, data)
		SELECT a.id, 'release_note', 'release_note:' || (e->>'note'), 'in_app', e->>'title', e->>'summary', coalesce(p.at, now()), e - 'title' - 'summary'
		FROM accounts a CROSS JOIN jsonb_array_elements($1::jsonb) e LEFT JOIN published p ON p.note = e->>'note'
		WHERE $2 = 0 OR a.id = $2
		ON CONFLICT (account_id, dedupe_key) DO UPDATE SET title = excluded.title, body = excluded.body, data = excluded.data
			WHERE (n.title, n.body, n.data) IS DISTINCT FROM (excluded.title, excluded.body, excluded.data)`, notes, account)
	return err
}
