package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// File limits.
const (
	MaxFileBytes     = 256 << 10 // a file's content
	MaxPathBytes     = 512
	maxPathDepth     = 8
	maxSearchResults = 50
	maxQueryBytes    = 500
)

// File is one bot file. Content is empty in a listing.
type File struct {
	ID        string    `json:"id"`
	BotID     string    `json:"botId"`
	Path      string    `json:"path"`
	Content   string    `json:"content,omitempty"`
	Size      int       `json:"size"`
	SHA256    string    `json:"sha256"`
	Origin    string    `json:"originClass"`
	Revision  int       `json:"revision"`
	UpdatedBy string    `json:"updatedBy"`
	UpdatedAt time.Time `json:"updatedAt" tstype:"string"`

	Warning string `json:"-"` // what a turn's own write is told of the file's size (HostWriteFile)
}

// SearchHit is one file a search matched, with a snippet of where.
type SearchHit struct {
	Path    string  `json:"path"`
	Snippet string  `json:"snippet"`
	Rank    float32 `json:"rank"`
}

// CleanPath is p as a bot file path, or why it is not one: a relative path of at most 512 bytes
// and 8 segments, in UTF-8, without empty, . or .. segments, a leading /, backslashes, NUL or
// other control characters.
func CleanPath(p string) (string, error) {
	switch {
	case p == "":
		return "", bad("a file path is required, such as MEMORY.md or memory/2026-12-20.md")
	case len(p) > MaxPathBytes:
		return "", bad("file path is longer than %d bytes", MaxPathBytes)
	case !utf8.ValidString(p):
		return "", bad("file path is not UTF-8")
	case strings.HasPrefix(p, "/"):
		return "", bad("file path %q is absolute: give it relative to the bot's files (MEMORY.md)", p)
	case strings.ContainsRune(p, '\\'):
		return "", bad("file path %q has a backslash: separate directories with /", p)
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return "", bad("file path has a control character")
		}
	}
	segs := strings.Split(p, "/")
	if len(segs) > maxPathDepth {
		return "", bad("file path %q is deeper than %d directories", p, maxPathDepth)
	}
	for _, s := range segs {
		switch s {
		case "":
			return "", bad("file path %q has an empty segment", p)
		case ".", "..":
			return "", bad("file path %q has a %s segment: a bot reads and writes only its own files", p, s)
		}
		if strings.TrimSpace(s) != s {
			return "", bad("file path %q has a segment starting or ending with a space", p)
		}
	}
	return p, nil
}

func checkContent(content string) error {
	if len(content) > MaxFileBytes {
		return &Error{Status: 413, Msg: "file content is " + hostclient.KiB(int64(len(content))) + ": a bot file may be at most 256 KiB, so nothing was saved. Shorten it, or split it into several files"}
	}
	if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
		return bad("file content must be UTF-8 text without NUL characters")
	}
	return nil
}

// SHA256 is the hex SHA-256 of content, as bot_files.sha256 keeps it.
func SHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// writeFile writes content at path for botID in tx, recording a revision. expect, when set, is
// the SHA-256 the current content must have, or "new" when the file must not exist yet.
func writeFile(ctx context.Context, tx pgx.Tx, account int64, botID string, actor Actor, path, content, expect string, now time.Time) (File, error) {
	sum := SHA256(content)
	var curID, curSum string
	var curRev int
	err := tx.QueryRow(ctx, `SELECT id::text, sha256, revision FROM bot_files WHERE bot_id = $1 AND path = $2 FOR UPDATE`, botID, path).Scan(&curID, &curSum, &curRev)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return File{}, err
	}
	switch expect {
	case "":
	case "new":
		if exists {
			return File{}, conflict("%s already exists (sha256 %s)", path, curSum)
		}
	default:
		if !exists || curSum != expect {
			return File{}, conflict("%s changed: its sha256 is %q, not the expected %q; read it again", path, curSum, expect)
		}
	}
	f := File{BotID: botID, Path: path, Size: len(content), SHA256: sum, Origin: actor.Origin, UpdatedBy: actor.Name, UpdatedAt: now}
	if exists {
		f.ID, f.Revision = curID, curRev+1
		if _, err := tx.Exec(ctx, `UPDATE bot_files SET content = $2, sha256 = $3, origin_class = $4, revision = $5, updated_by = $6, updated_at = $7 WHERE id = $1`,
			curID, content, sum, actor.Origin, f.Revision, actor.Name, now); err != nil {
			return File{}, err
		}
	} else {
		f.Revision = 1
		if err := tx.QueryRow(ctx, `INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class, revision, updated_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 1, $7, $8, $8) RETURNING id::text`, account, botID, path, content, sum, actor.Origin, actor.Name, now).Scan(&f.ID); err != nil {
			return File{}, err
		}
	}
	if err := revision(ctx, tx, account, botID, f.ID, path, f.Revision, "write", content, sum, actor, now); err != nil {
		return File{}, err
	}
	return f, noteSaved(ctx, tx, account, botID, actor.TurnID, path, int64(len(content)), sum, now)
}

func revision(ctx context.Context, tx pgx.Tx, account int64, botID, fileID, path string, rev int, op, content, sum string, actor Actor, now time.Time) error {
	var turn any
	if actor.TurnID != "" {
		turn = actor.TurnID
	}
	_, err := tx.Exec(ctx, `INSERT INTO bot_file_revisions (account_id, bot_id, file_id, path, revision, op, content, sha256, size_bytes, origin_class, actor, turn_id, at, caller)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		account, botID, fileID, path, rev, op, content, sum, len(content), actor.Origin, actor.Name, turn, now, audit.Caller(ctx))
	return err
}

// PutFile writes content at path among the files of the account's bot ref names, atomically
// with its revision. expectSHA256, when set, must be the current content's SHA-256 ("new": the
// file must not exist), so two writers never lose each other's change.
func (s *Store) PutFile(ctx context.Context, account int64, actor Actor, ref, path, content, expectSHA256 string) (File, error) {
	path, err := CleanPath(path)
	if err != nil {
		return File{}, err
	}
	if err := checkContent(content); err != nil {
		return File{}, err
	}
	var out File
	err = s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		actions, err := s.useTokenWithActions(ctx, tx, account, actor, ActionBotFilePut, b.ID)
		if err != nil {
			return err
		}
		if err := tokenMayChange(actor, b, actions); err != nil {
			return err
		}
		had, err := loadBotFileContentsTx(ctx, tx, b.ID, []string{path})
		if err != nil {
			return err
		}
		if out, err = writeFile(ctx, tx, account, b.ID, actor, path, content, strings.TrimSpace(expectSHA256), s.now()); err != nil {
			return err
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return err
		}
		return s.recordFile(ctx, tx, account, actor, actions, ActionBotFilePut, "Write "+path+" of the bot "+b.Name, b, had, map[string]string{path: content})
	})
	return out, err
}

// DeleteFile removes path from the files of the account's bot ref names, recording a delete
// revision.
func (s *Store) DeleteFile(ctx context.Context, account int64, actor Actor, ref, path string) error {
	path, err := CleanPath(path)
	if err != nil {
		return err
	}
	return s.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		actions, err := s.useTokenWithActions(ctx, tx, account, actor, ActionBotFileDelete, b.ID)
		if err != nil {
			return err
		}
		if err := tokenMayChange(actor, b, actions); err != nil {
			return err
		}
		had, err := loadBotFileContentsTx(ctx, tx, b.ID, []string{path})
		if err != nil {
			return err
		}
		if err := deleteFile(ctx, tx, account, b.ID, actor, path, s.now()); err != nil {
			return err
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return err
		}
		return s.recordFile(ctx, tx, account, actor, actions, ActionBotFileDelete, "Delete "+path+" of the bot "+b.Name, b, had, nil)
	})
}

// recordFile is recordDirect for a change to one of b's files, was and is its content before and after (none: no file).
func (s *Store) recordFile(ctx context.Context, tx pgx.Tx, account int64, actor Actor, actions []string, what, summary string, b Bot, was, is map[string]string) error {
	if actor.TokenID == "" {
		return nil
	}
	now, err := loadBot(ctx, tx, account, b.ID, false)
	if err != nil {
		return err
	}
	before := snapshotFromBot(b, false, was)
	return s.recordDirect(ctx, tx, account, actor, actions, ActionBotUpdate, what, summary, &before, snapshotFromBot(now, false, is))
}

func deleteFile(ctx context.Context, tx pgx.Tx, account int64, botID string, actor Actor, path string, now time.Time) error {
	var id string
	var rev int
	err := tx.QueryRow(ctx, `DELETE FROM bot_files WHERE bot_id = $1 AND path = $2 RETURNING id::text, revision`, botID, path).Scan(&id, &rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := revision(ctx, tx, account, botID, id, path, rev+1, "delete", "", "", actor, now); err != nil {
		return err
	}
	return noteSaved(ctx, tx, account, botID, actor.TurnID, path, 0, "", now)
}

const fileColumns = `id::text, bot_id::text, path, size_bytes, sha256, origin_class, revision, updated_by, updated_at`

func scanFile(row pgx.Row, withContent bool) (File, error) {
	var f File
	dest := []any{&f.ID, &f.BotID, &f.Path, &f.Size, &f.SHA256, &f.Origin, &f.Revision, &f.UpdatedBy, &f.UpdatedAt}
	if withContent {
		dest = append(dest, &f.Content)
	}
	err := row.Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// listFiles is botID's files, by path, without their content. prefix, when set, keeps the paths
// under it.
func (s *Store) listFiles(ctx context.Context, account int64, botID, prefix string) ([]File, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+fileColumns+` FROM bot_files WHERE account_id = $1 AND bot_id = $2
		AND ($3 = '' OR starts_with(path, $3)) ORDER BY path`, account, botID, prefix)
	if err != nil {
		return nil, err
	}
	out := []File{}
	for rows.Next() {
		f, err := scanFile(rows, false)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) readFile(ctx context.Context, account int64, botID, path string) (File, error) {
	path, err := CleanPath(path)
	if err != nil {
		return File{}, err
	}
	return scanFile(s.DB.QueryRow(ctx, `SELECT `+fileColumns+`, content FROM bot_files WHERE account_id = $1 AND bot_id = $2 AND path = $3`,
		account, botID, path), true)
}

// searchFiles is a full-text search of botID's files, and only its: the best matches first.
func (s *Store) searchFiles(ctx context.Context, account int64, botID, query string, limit int) ([]SearchHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, bad("a search needs words to look for")
	}
	if len(query) > maxQueryBytes || strings.ContainsRune(query, 0) {
		return nil, bad("the search is longer than %d bytes", maxQueryBytes)
	}
	if limit <= 0 || limit > maxSearchResults {
		limit = 20
	}
	rows, err := s.DB.Query(ctx, `SELECT path,
			ts_headline('english', content, q, 'MaxWords=30, MinWords=10, MaxFragments=1'),
			ts_rank(to_tsvector('english'::regconfig, path || ' ' || content), q)
		FROM bot_files, websearch_to_tsquery('english', $3) q
		WHERE account_id = $1 AND bot_id = $2 AND to_tsvector('english'::regconfig, path || ' ' || content) @@ q
		ORDER BY 3 DESC, path LIMIT $4`, account, botID, query, limit)
	if err != nil {
		return nil, err
	}
	out := []SearchHit{}
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.Path, &h.Snippet, &h.Rank); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ListFiles is the files of the account's bot ref names, without content.
func (s *Store) ListFiles(ctx context.Context, account int64, ref, prefix string) ([]File, error) {
	b, err := s.Get(ctx, account, ref)
	if err != nil {
		return nil, err
	}
	return s.listFiles(ctx, account, b.ID, prefix)
}

// ReadFile is one file of the account's bot ref names, with its content.
func (s *Store) ReadFile(ctx context.Context, account int64, ref, path string) (File, error) {
	b, err := s.Get(ctx, account, ref)
	if err != nil {
		return File{}, err
	}
	return s.readFile(ctx, account, b.ID, path)
}

// SearchFiles searches the files of the account's bot ref names, and no other bot's.
func (s *Store) SearchFiles(ctx context.Context, account int64, ref, query string, limit int) ([]SearchHit, error) {
	b, err := s.Get(ctx, account, ref)
	if err != nil {
		return nil, err
	}
	return s.searchFiles(ctx, account, b.ID, query, limit)
}
