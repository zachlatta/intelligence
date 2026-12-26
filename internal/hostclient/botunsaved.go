package hostclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Unsaved files (README, Bots: Files that were not saved). A workspace file that a collect cannot take is
// reported with why, and its content is kept: the next turn's layout writes the saved version over it.
const (
	botUnsavedDir      = "unsaved" // in the bot's main folder: what could not be saved, whole
	botMaxUnsavedPlain = 200       // files beside a SKILL.md that one collect names one by one
)

// Why a file was not saved, as bot_unsaved_files.reason has it.
const (
	BotUnsavedTooLarge    = "too_large"
	BotUnsavedBinary      = "binary"
	BotUnsavedNotUTF8     = "not_utf8"
	BotUnsavedCollectFull = "collect_full"
	BotUnsavedSymlink     = "symlink"
	BotUnsavedNotRegular  = "not_regular"
	BotUnsavedUnreadable  = "unreadable"
	BotUnsavedTooMany     = "too_many"
)

// BotUnsavedFile is a workspace file a collect could not take. Kept is where its whole content is: a copy in
// the bot's unsaved folder or, InPlace, the file itself, which a layout keeps before it writes another version
// there (keepNeverSent). SHA256 is its content's (a link's: of where it leads), so that a change shows; empty
// when it could not be read. More (BotUnsavedTooMany): how many files there are beside Path.
type BotUnsavedFile struct {
	Path    string `json:"path"`
	Reason  string `json:"reason"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
	Kept    string `json:"kept,omitempty"`
	InPlace bool   `json:"inPlace,omitempty"`
	More    int    `json:"more,omitempty"`
}

// KiB is n bytes in KiB, rounded up to a tenth, so a file over the limit never reads as at it.
func KiB(n int64) string {
	tenths := (n*10 + 1023) / 1024
	return fmt.Sprintf("%d.%d KiB", tenths/10, tenths%10)
}

// readSavable is the content of the workspace file at full, or why it cannot be saved.
func readSavable(full string, size int64) ([]byte, string) {
	if size > BotFileMaxBytes {
		return nil, BotUnsavedTooLarge
	}
	b, err := os.ReadFile(full)
	switch {
	case err != nil:
		return nil, BotUnsavedUnreadable
	case len(b) > BotFileMaxBytes:
		return nil, BotUnsavedTooLarge
	case bytes.IndexByte(b, 0) >= 0:
		return nil, BotUnsavedBinary
	case !utf8.Valid(b):
		return nil, BotUnsavedNotUTF8
	}
	return b, ""
}

// botMainDir is the bot's main folder, of which dir is a lane's, or dir itself.
func botMainDir(dir string) string {
	if up := filepath.Dir(dir); filepath.Base(up) == botLanesDir && botUUIDRe.MatchString(filepath.Base(dir)) {
		return filepath.Dir(up)
	}
	return dir
}

// linksToShared reports whether the link at full leads to a file of the bot's own: linkShared makes those,
// and what they lead to is no loss.
func linksToShared(main, full string) bool {
	to, err := os.Readlink(full)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(to) {
		dir, err := filepath.EvalSymlinks(filepath.Dir(full))
		if err != nil {
			return false
		}
		if to, err = filepath.EvalSymlinks(filepath.Join(dir, to)); err != nil {
			return false
		}
		if main, err = filepath.EvalSymlinks(main); err != nil {
			return false
		}
	}
	return strings.HasPrefix(filepath.Clean(to), main+string(filepath.Separator))
}

// keepUnsaved keeps the file at rel in dir whole in main's unsaved folder, and returns where, with the
// SHA-256 of the copy. Content it has already is not kept twice, and nothing there is written over. A file
// that cannot be copied (no permission to read it, a full disk) is moved there as it is, with no SHA-256.
func keepUnsaved(main, dir, rel string) (kept, sum string, err error) {
	to := filepath.Join(main, botUnsavedDir)
	if err := ownDir(to); err != nil {
		return "", "", err
	}
	from := filepath.Join(dir, filepath.FromSlash(rel))
	flat := strings.ReplaceAll(rel, "/", "-")
	if len(flat) > 200 { // keep its end, the name and its extension
		flat = strings.ToValidUTF8(flat[len(flat)-200:], "")
	}
	kept, sum, err = copyUnsaved(from, to, flat)
	if err == nil {
		return kept, sum, nil
	}
	if kept, merr := linkNew(from, to, "moved", flat, ""); merr != nil {
		return "", "", fmt.Errorf("keep %s: %w", rel, errors.Join(err, merr))
	} else if merr := os.Remove(from); merr != nil {
		return "", "", fmt.Errorf("keep %s: %w", rel, errors.Join(err, merr))
	} else {
		return kept, "", nil
	}
}

func copyUnsaved(from, to, flat string) (string, string, error) {
	src, err := openRegular(from)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(to, ".write-*")
	if err != nil {
		return "", "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), src)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return "", "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	kept, err := linkNew(tmp.Name(), to, sum[:12], flat, sum)
	return kept, sum, err
}

// linkNew gives the file at from a new name in dir, <prefix>-<flat> or, where another file has that,
// <prefix>-2-<flat> and so on. One there whose content is sum already is the answer as it is.
func linkNew(from, dir, prefix, flat, sum string) (string, error) {
	for n := 1; ; n++ {
		name := prefix + "-" + flat
		if n > 1 {
			name = fmt.Sprintf("%s-%d-%s", prefix, n, flat)
		}
		at := filepath.Join(dir, name)
		err := os.Link(from, at)
		if err == nil || n == 1000 || !errors.Is(err, fs.ErrExist) {
			return at, err
		}
		if sum != "" && fileSum(at) == sum {
			return at, nil
		}
	}
}

// openRegular opens the file at p to read, never through a link, nor a pipe that would wait for a writer.
func openRegular(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", p)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func fileSum(p string) string {
	f, err := openRegular(p)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// keepIfUnsavable keeps the workspace file at rel in dir, about to be written over or removed, when no
// collect could save it: its turn was canceled, or its collect was lost.
func keepIfUnsavable(dir, rel string) error {
	if _, ok := BotWorkspaceKind(rel); !ok {
		return nil
	}
	full := filepath.Join(dir, filepath.FromSlash(rel))
	st, err := os.Lstat(full)
	if err != nil || !st.Mode().IsRegular() {
		return nil //nolint:nilerr // nothing there to lose
	}
	if _, why := readSavable(full, st.Size()); why == "" {
		return nil
	}
	_, _, err = keepUnsaved(botMainDir(dir), dir, rel)
	return err
}

// keepNeverSent keeps the file at rel in dir, about to be written over with content, when it is one beside a
// SKILL.md that dir was never sent (synced: notedSkillFiles) and differs: a collect may have left it in place
// (past the 8 MiB, or the number of files) though nothing is wrong with it.
func keepNeverSent(dir, rel, content string, synced map[string]string) error {
	if _, had := synced[rel]; had || !BotSkillCompanion(rel) {
		return nil
	}
	full := filepath.Join(dir, filepath.FromSlash(rel))
	st, err := os.Lstat(full)
	if err != nil || !st.Mode().IsRegular() || st.Size() == int64(len(content)) && fileSum(full) == sha256Hex(content) {
		return nil //nolint:nilerr // nothing there to lose
	}
	_, _, err = keepUnsaved(botMainDir(dir), dir, rel)
	return err
}

// unsavedFiles gathers what a collect of dir cannot take. In a container's folder, which goes with its
// turn, every one is copied; else a file beside a SKILL.md that the server never had stays in its place.
type unsavedFiles struct {
	main, dir string
	container func() (string, error) // for a container's folder: main, made if missing
	list      []BotUnsavedFile
	plain     int             // of list, those left in place
	many      *BotUnsavedFile // those past what a folder syncs, as one
	lost      bool            // one could not be kept
}

// add notes the regular file at rel. had: the server has a version of it, which the next turn is sent.
func (u *unsavedFiles) add(rel string, size int64, reason string, had bool) {
	f := BotUnsavedFile{Path: rel, Reason: reason, Size: size}
	if u.container != nil || had || !BotSkillCompanion(rel) {
		kept, sum, err := u.keep(rel)
		if err != nil {
			log.Printf("bot folder %s: %v", u.dir, err)
			u.lost = true
		}
		f.Kept, f.SHA256 = kept, sum
		if u.container != nil && kept != "" {
			f.Kept = path.Join(runner.BotWorkDir, botUnsavedDir, filepath.Base(kept))
		}
	} else {
		f.Kept, f.InPlace = filepath.Join(u.dir, filepath.FromSlash(rel)), true
		if u.plain++; u.plain > botMaxUnsavedPlain {
			reason = BotUnsavedTooMany
		}
		if reason != BotUnsavedTooMany || u.many == nil {
			f.SHA256 = fileSum(f.Kept)
		}
	}
	if reason != BotUnsavedTooMany {
		u.list = append(u.list, f)
	} else if u.many != nil {
		u.many.More++
	} else {
		f.Reason = reason
		u.many = &f
	}
}

func (u *unsavedFiles) keep(rel string) (kept, sum string, err error) {
	if u.main == "" && u.container != nil {
		if u.main, err = u.container(); err != nil {
			return "", "", err
		}
	}
	return keepUnsaved(u.main, u.dir, rel)
}

// note notes what is no regular file, and stays where it is.
func (u *unsavedFiles) note(rel, reason string) {
	f := BotUnsavedFile{Path: rel, Reason: reason}
	full := filepath.Join(u.dir, filepath.FromSlash(rel))
	if to, err := os.Readlink(full); err == nil {
		f.SHA256 = sha256Hex(to)
	}
	if u.container == nil {
		f.Kept, f.InPlace = full, true
	}
	u.list = append(u.list, f)
}

func (u *unsavedFiles) all() []BotUnsavedFile {
	if u.many != nil {
		return append(u.list, *u.many)
	}
	return u.list
}

// layUnsaved copies what main's unsaved folder keeps into dir, a new container's folder.
func layUnsaved(main, dir string) error {
	es, err := os.ReadDir(filepath.Join(main, botUnsavedDir))
	if errors.Is(err, fs.ErrNotExist) || len(es) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	to := filepath.Join(dir, botUnsavedDir)
	if err := ownDir(to); err != nil {
		return err
	}
	for _, e := range es {
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if err := copyNew(filepath.Join(main, botUnsavedDir, e.Name()), filepath.Join(to, e.Name())); err != nil {
			log.Printf("bot folder %s: %v", main, err) // one moved there unread: it stays on the host
		}
	}
	return nil
}

func copyNew(from, to string) error {
	src, err := openRegular(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return errors.Join(err, dst.Close())
}
