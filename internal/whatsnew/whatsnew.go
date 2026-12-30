// Package whatsnew holds Intelligence's release notes: what each user-visible feature is and a demo
// of it. Each is a file of its own, entries/<id>.json (the older ones are together
// in entries.json), with its demo in media/, all built into the binary, and the server syncs them
// into the whats_new table when it starts, so they read with SQL like all other state. Each
// account's seen entries are in whats_new_seen, written through POST /api/whats-new/seen.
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

// Sync makes the whats_new table hold exactly entries: it adds the new, changes the edited and
// removes the gone (and with them who had seen them), in one transaction. The database gives each new
// one its published_at, now, the same for all of one Sync; nothing here ever changes it.
func Sync(ctx context.Context, p *pgxpool.Pool, entries []Entry) error {
	return pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		ids := make([]string, len(entries))
		for i, e := range entries {
			if _, err := time.Parse(time.DateOnly, e.Released); err != nil && e.Released != "" {
				return fmt.Errorf("entry %s: released %q is not YYYY-MM-DD", e.ID, e.Released)
			}
			media := ""
			if e.Media != "" {
				media = MediaURL + e.Media
			}
			ids[i] = e.ID
			// a note with no typed day has the day it was added: a build before published_at goes by it
			if _, err := tx.Exec(ctx, `INSERT INTO whats_new AS w (id, released_on, title, summary, media_url, media_alt, position)
				VALUES ($1, coalesce(nullif($2, '')::date, (now() AT TIME ZONE 'utc')::date), $3, $4, $5, $6, $7)
				ON CONFLICT (id) DO UPDATE SET released_on = coalesce(nullif($2, '')::date, w.released_on), title = excluded.title,
					summary = excluded.summary, media_url = excluded.media_url, media_alt = excluded.media_alt,
					position = excluded.position`,
				e.ID, e.Released, e.Title, e.Summary, media, e.MediaAlt, i); err != nil {
				return fmt.Errorf("entry %s: %w", e.ID, err)
			}
		}
		_, err := tx.Exec(ctx, "DELETE FROM whats_new WHERE NOT (id = ANY ($1))", ids)
		return err
	})
}
