package bot

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Files that were not saved (README, Bots: Files that were not saved). What a turn left in its folder that
// its collect could not take, and each saved file that comes near the limit, is a row of
// bot_unsaved_files; the bot's next turn, in any thread, is told of each once.
const (
	warnFileBytes    = 200 << 10 // a saved file from this size is near MaxFileBytes
	unsavedNearLimit = "near_limit"
	maxUnsavedTold   = 20 // in one prompt; the rest are the next turn's
	maxKeptPathBytes = 1024
)

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// unsavedReasons is what the prompt says of each reason but unsavedNearLimit; %s is the file's size.
var unsavedReasons = map[string]string{
	hostclient.BotUnsavedTooLarge:    "is %s, over the limit of 256 KiB",
	hostclient.BotUnsavedBinary:      "(%s) is binary: it has a NUL byte, and only text is saved",
	hostclient.BotUnsavedNotUTF8:     "(%s) is not UTF-8 text",
	hostclient.BotUnsavedCollectFull: "(%s) is past the 8 MiB of changes that one turn's end saves",
	hostclient.BotUnsavedSymlink:     "is a symlink that leads out of your directory, and only regular files are saved",
	hostclient.BotUnsavedNotRegular:  "is not a regular file",
	hostclient.BotUnsavedUnreadable:  "(%s) could not be read",
	hostclient.BotUnsavedTooMany:     "(%s) is past the number of files beside your SKILL.md files that are saved",
}

// toldHad is the condition that turn told (by its alias) has had its prompt, and did not fail with it.
const toldHad = `(told.status NOT IN ('queued', 'failed', 'canceled'))`

// UnsavedFile is a row of bot_unsaved_files as a turn is told of it.
type UnsavedFile struct {
	id                         int64
	Path, Reason, Host, KeptAt string
	Size                       int64
	More                       int
	InPlace                    bool // KeptAt is the file's own place, not a copy
}

// kib is n bytes in KiB, rounded up to a tenth, so a file over the limit never reads as at it.
func kib(n int64) string {
	tenths := (n*10 + 1023) / 1024
	return fmt.Sprintf("%d.%d KiB", tenths/10, tenths%10)
}

// recordUnsaved records what turn t's collect could not take, as its host reports it. The same file left
// for the same reason and kept in the same place is the record there is, told or not, until its content, size
// or number changes: then that one is settled, and a new one is to be told. So is the record of a file left in
// its place in t's folder that this collect of the folder no longer has.
func recordUnsaved(ctx context.Context, tx pgx.Tx, t Turn, files []hostclient.BotUnsavedFile, now time.Time) error {
	var paths, reasons, places []string
	for _, f := range files {
		p, err := CleanPath(f.Path)
		if _, ok := unsavedReasons[f.Reason]; !ok || err != nil || f.Size < 0 || f.More < 0 {
			continue
		}
		kept, sum := f.Kept, f.SHA256
		if len(kept) > maxKeptPathBytes || !utf8.ValidString(kept) || strings.ContainsFunc(kept, unicode.IsControl) {
			kept = ""
		}
		if !sha256Re.MatchString(sum) {
			sum = ""
		}
		paths, reasons, places = append(paths, p), append(reasons, f.Reason), append(places, kept)
		more := min(f.More, 1<<30)
		if _, err := tx.Exec(ctx, `UPDATE bot_unsaved_files SET resolved_at = $5 WHERE bot_id = $1 AND path = $2 AND reason = $3 AND kept_path = $4 AND resolved_at IS NULL
			AND (size_bytes, sha256, more) IS DISTINCT FROM ($6::bigint, $7::text, $8::int)`, t.BotID, p, f.Reason, kept, now, f.Size, sum, more); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO bot_unsaved_files (account_id, bot_id, turn_id, path, reason, size_bytes, sha256, more, host, kept_path, in_place, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (bot_id, path, reason, kept_path) WHERE resolved_at IS NULL DO NOTHING`,
			t.Account, t.BotID, t.ID, p, f.Reason, f.Size, sum, more, t.Host, kept, f.InPlace && kept != "", now); err != nil {
			return err
		}
	}
	// A turn's folder is its lane's, or with no own_folder the bot's main one, on its host; a container's is no
	// one else's, and has nothing in place.
	_, err := tx.Exec(ctx, `UPDATE bot_unsaved_files u SET resolved_at = $3 FROM bot_turns o, bot_turns me
		WHERE u.bot_id = $1 AND u.in_place AND u.resolved_at IS NULL AND o.id = u.turn_id AND me.id = $2
			AND me.runtime = o.runtime AND me.host = o.host AND me.own_folder = o.own_folder AND (NOT me.own_folder OR me.lane_id = o.lane_id)
			AND NOT EXISTS (SELECT 1 FROM unnest($4::text[], $5::text[], $6::text[]) r (path, reason, place)
				WHERE r.path = u.path AND r.reason = u.reason AND r.place = u.kept_path)`, t.BotID, t.ID, now, paths, reasons, places)
	return err
}

// noteSaved follows a save of the file at p (size bytes, with SHA-256 sum), or its deletion (0 and ""): what
// was not saved of it before is settled once a turn has been told, or when this is that very content, and a
// file near the limit is noted until it is smaller. A copy under conflicts/ is no file to keep short.
func noteSaved(ctx context.Context, tx pgx.Tx, account int64, botID, turnID, p string, size int64, sum string, now time.Time) error {
	near := size >= warnFileBytes && !strings.HasPrefix(p, conflictsDir+"/")
	if _, err := tx.Exec(ctx, `UPDATE bot_unsaved_files u SET resolved_at = $3 WHERE bot_id = $1 AND path = $2 AND resolved_at IS NULL
		AND CASE WHEN reason = '`+unsavedNearLimit+`' THEN NOT $4
			ELSE sha256 <> '' AND sha256 = $5 OR EXISTS (SELECT 1 FROM bot_turns told WHERE told.id = u.told_turn_id AND `+toldHad+`) END`,
		botID, p, now, near, sum); err != nil || !near {
		return err
	}
	var turn any
	if turnID != "" {
		turn = turnID
	}
	_, err := tx.Exec(ctx, `INSERT INTO bot_unsaved_files (account_id, bot_id, turn_id, path, reason, size_bytes, sha256, created_at)
		VALUES ($1, $2, $3, $4, '`+unsavedNearLimit+`', $5, $6, $7)
		ON CONFLICT (bot_id, path, reason, kept_path) WHERE resolved_at IS NULL DO UPDATE SET size_bytes = excluded.size_bytes, sha256 = excluded.sha256`,
		account, botID, turn, p, size, sum, now)
	return err
}

// warnNearLimit is what turn t's own write of f is answered beside it, "" when f is not near the limit or
// the bot was told so already. t counts as told.
func warnNearLimit(ctx context.Context, tx pgx.Tx, t Turn, f File) (string, error) {
	tag, err := tx.Exec(ctx, `UPDATE bot_unsaved_files u SET told_turn_id = $3 WHERE bot_id = $1 AND path = $2 AND reason = '`+unsavedNearLimit+`' AND resolved_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM bot_turns told WHERE told.id = u.told_turn_id AND `+toldHad+`)`, t.BotID, f.Path, t.ID)
	if err != nil || tag.RowsAffected() == 0 {
		return "", err
	}
	return f.Path + " was saved, but it is " + kib(int64(f.Size)) + " and a file may be at most 256 KiB: past that it is not saved. Shorten it, or split it into several files.", nil
}

// tellUnsaved is botID's open records no turn was told of yet (as tellConflicts), now told to turn: what was
// not saved first, then what is near the limit.
func tellUnsaved(ctx context.Context, tx pgx.Tx, botID, turn string) ([]UnsavedFile, error) {
	rows, err := tx.Query(ctx, `UPDATE bot_unsaved_files SET told_turn_id = $2 WHERE id IN (
			SELECT u.id FROM bot_unsaved_files u WHERE u.bot_id = $1 AND u.resolved_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM bot_turns told WHERE told.id = u.told_turn_id AND `+toldHad+`)
			ORDER BY u.reason = '`+unsavedNearLimit+`', u.id LIMIT $3)
		RETURNING id, path, reason, host, kept_path, size_bytes, more, in_place`, botID, turn, maxUnsavedTold)
	if err != nil {
		return nil, err
	}
	files, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (UnsavedFile, error) {
		var f UnsavedFile
		return f, r.Scan(&f.id, &f.Path, &f.Reason, &f.Host, &f.KeptAt, &f.Size, &f.More, &f.InPlace)
	})
	slices.SortFunc(files, func(a, b UnsavedFile) int { return cmp.Compare(a.id, b.id) })
	return files, err
}

// writeUnsaved tells a turn which files were not saved, why and where their content is, and which come near
// the limit.
func writeUnsaved(b *strings.Builder, files []UnsavedFile) {
	name := func(s string) string { return "`" + neutralizeAttachments(s) + "`" }
	lost, near := "", ""
	for _, f := range files {
		if f.Reason == unsavedNearLimit {
			near += "- " + name(f.Path) + " is " + kib(f.Size) + "\n"
			continue
		}
		why := unsavedReasons[f.Reason]
		if strings.Contains(why, "%s") {
			why = fmt.Sprintf(why, kib(f.Size))
		}
		if f.More > 0 {
			why += fmt.Sprintf(", and so are %d more", f.More)
		}
		lost += "- " + name(f.Path) + " " + why
		switch {
		case f.KeptAt == "", f.Reason == hostclient.BotUnsavedSymlink, f.Reason == hostclient.BotUnsavedNotRegular:
			lost += ". It was left where it is, on " + name(f.Host) + "\n"
		case f.InPlace:
			lost += ". It is only on " + name(f.Host) + ", at " + name(f.KeptAt) + " (in your main directory's `unsaved` once another version is saved there)\n"
		default:
			lost += ". All of it is kept on " + name(f.Host) + " at " + name(f.KeptAt) + "\n"
		}
	}
	if lost != "" {
		b.WriteString("\n## Files of yours that were not saved\n\n" +
			"An earlier turn of yours left these, and they could not be saved: your directory has the version saved before, if there was one. " +
			"Put what is missing back in files that can be saved (split a long one), then delete the kept copy. You are told this once.\n" + lost)
	}
	if near != "" {
		b.WriteString("\n## Files near the size limit\n\n" +
			"A file may be at most 256 KiB: past that it is not saved. Shorten these, or split them into several files, before they reach it. You are told this once.\n" + near)
	}
}
