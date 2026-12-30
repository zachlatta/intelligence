package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unsavedFile is an entry of a collect's "unsaved", as the server reads it.
type unsavedFile struct {
	Path, Reason, Kept, SHA256 string
	Size                       int64
	More                       int
	InPlace                    bool
}

// collectUnsaved runs lane's bot_workspace_collect as the server queues it, and returns what it could
// not save, by path.
func collectUnsaved(t *testing.T, w *Watcher, lane string, base map[string]string) map[string]unsavedFile {
	t.Helper()
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testTurnID, LaneID: lane, Base: base})
	res, err := w.Execute(context.Background(), Command{ID: "collect", Kind: BotWorkspaceCollectKind, Args: args})
	if err != nil {
		t.Fatal(err)
	}
	return unsavedOf(t, res)
}

func unsavedOf(t *testing.T, res CommandResult) map[string]unsavedFile {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		BotFiles struct{ Unsaved []unsavedFile }
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	by := map[string]unsavedFile{}
	for _, u := range out.BotFiles.Unsaved {
		by[u.Path] = u
	}
	return by
}

// copiesOf counts the regular files under root whose content is content.
func copiesOf(t *testing.T, root, content string) int {
	t.Helper()
	n := 0
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil && string(b) == content {
			n++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// What a turn left in a file that cannot be saved outlives the next two turns, of its own folder and of
// another, whether or not the server has an older version, and the collect says where it is.
func TestAFileThatWasNotSavedIsKeptAcrossTheNextTurns(t *testing.T) {
	t.Parallel()
	const p = "memory/2026-12-20.md"
	for name, c := range map[string]struct{ content, reason string }{
		"over the limit": {strings.Repeat("a line of the day\n", 16<<10), "too_large"},
		"one byte over":  {strings.Repeat("x", BotFileMaxBytes+1), "too_large"},
		"not UTF-8":      {"caf\xe9 at noon\n", "not_utf8"},
		"binary":         {"a\x00b", "binary"},
	} {
		for _, lane := range []string{"", testLane} {
			for _, saved := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, lane %q, saved before %v", name, lane, saved), func(t *testing.T) {
					t.Parallel()
					w := &Watcher{BotsDir: t.TempDir()}
					var files []BotFile
					base := map[string]string{}
					if saved {
						files = []BotFile{{Path: p, Content: "- morning\n"}}
						base[p] = sha256Hex("- morning\n")
					}
					start := func(lane string) string {
						t.Helper()
						dir, err := w.prepareBotDir(botLane{testBotID, lane}, BotTurnStartArgs{TurnID: testTurnID, Files: files})
						if err != nil {
							t.Fatal(err)
						}
						return dir
					}
					writeBot(t, c.content, start(lane), p)
					u, ok := collectUnsaved(t, w, lane, base)[p]
					if !ok || u.Reason != c.reason || u.Size != int64(len(c.content)) || !filepath.IsAbs(u.Kept) {
						t.Errorf("collect says %+v of it, want %s, its size and where it is", u, c.reason)
					}
					for _, next := range []string{lane, testOtherLane, lane} {
						dir := start(next)
						if saved && readBot(t, dir, p) != "- morning\n" {
							t.Errorf("the next turn does not have the saved version")
						}
						if again := collectUnsaved(t, w, next, base); len(again) != 0 {
							t.Errorf("a turn that touched nothing left %+v", again)
						}
					}
					if n := copiesOf(t, w.BotsDir, c.content); n != 1 {
						t.Fatalf("%d copies of it are left after three more turns, want the one kept", n)
					}
					if u.Kept != "" && readBot(t, u.Kept) != c.content {
						t.Errorf("%s is not what the turn wrote", u.Kept)
					}
				})
			}
		}
	}
}

// Files past the 8 MiB one collect returns are kept too, each by its own name.
func TestFilesPastWhatOneCollectReturnsAreKept(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	dir, err := w.prepareBotDir(botLane{testBotID, ""}, BotTurnStartArgs{TurnID: testTurnID})
	if err != nil {
		t.Fatal(err)
	}
	content := map[string]string{}
	for i := range 34 { // 32 of them are 8 MiB
		p := fmt.Sprintf("memory/%02d.md", i)
		content[p] = strings.Repeat(string(rune('A'+i)), BotFileMaxBytes)
		writeBot(t, content[p], dir, p)
	}
	got := collectUnsaved(t, w, "", nil)
	if len(got) != 2 {
		t.Fatalf("%d files not saved, want the 2 past 8 MiB", len(got))
	}
	if _, err := w.prepareBotDir(botLane{testBotID, ""}, BotTurnStartArgs{TurnID: testTurnID}); err != nil {
		t.Fatal(err)
	}
	for p, u := range got {
		if u.Reason != "collect_full" || u.Size != BotFileMaxBytes || readBot(t, u.Kept) != content[p] {
			t.Errorf("%s = %+v, want it kept whole", p, u)
		}
	}
}

// The links to the bot's shared files are no loss: nothing is said of them. A link that leads out of the
// bot's folder is not saved, and is said to be left.
func TestLinksToSharedFilesAreNotReported(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	main := filepath.Join(w.BotsDir, testBotID)
	logo := BotSkillsDir + "/triage/logo.png"
	writeBot(t, "\x89PNG\x00", main, logo)
	writeBot(t, "rules", main, "data/rules.md")
	lane, err := w.prepareBotDir(botLane{testBotID, testLane}, BotTurnStartArgs{TurnID: testTurnID})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Lstat(filepath.Join(lane, logo)); err != nil || st.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("the lane's logo is no link: %v (%v)", st, err)
	}
	for p, to := range map[string]string{"pages/rules.md": filepath.Join(main, "data/rules.md"), "pages/near.md": "../shared/data/rules.md", "pages/out.md": "/etc/hostname"} {
		if err := os.MkdirAll(filepath.Join(lane, "pages"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, filepath.Join(lane, p)); err != nil {
			t.Fatal(err)
		}
	}
	got := collectUnsaved(t, w, testLane, nil)
	if len(got) != 1 || got["pages/out.md"].Reason != "symlink" || !got["pages/out.md"].InPlace || got["pages/out.md"].Kept != filepath.Join(lane, "pages/out.md") {
		t.Errorf("reported %+v, want only the link that leads out", got)
	}
	if _, err := os.Lstat(filepath.Join(main, "unsaved")); !os.IsNotExist(err) {
		t.Errorf("a link was copied (%v)", err)
	}
}

// A file beside a SKILL.md that was never saved stays where it is, so it is named there, not copied.
func TestAnUnsavedSkillFileStaysWhereItIs(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	dir, err := w.prepareBotDir(botLane{testBotID, ""}, BotTurnStartArgs{TurnID: testTurnID})
	if err != nil {
		t.Fatal(err)
	}
	logo := BotSkillsDir + "/triage/logo.png"
	writeBot(t, "\x89PNG\x00", dir, logo)
	for range 2 {
		if u := collectUnsaved(t, w, "", nil)[logo]; u.Reason != "binary" || u.Kept != filepath.Join(dir, logo) || !u.InPlace || u.SHA256 != sha256Hex("\x89PNG\x00") {
			t.Errorf("logo = %+v, want it named in place", u)
		}
		if _, err := w.prepareBotDir(botLane{testBotID, ""}, BotTurnStartArgs{TurnID: testTurnID}); err != nil {
			t.Fatal(err)
		}
	}
	if n := copiesOf(t, w.BotsDir, "\x89PNG\x00"); n != 1 {
		t.Errorf("%d copies of the logo, want only its own", n)
	}
}

// Files past the number a folder syncs are one entry, however many there are.
func TestSkillFilesPastTheNumberSyncedAreOneEntry(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	dir := filepath.Join(w.BotsDir, testBotID)
	for i := range botMaxSkillFiles + 5 {
		writeBot(t, "x", dir, fmt.Sprintf("%s/triage/data/%04d.txt", BotSkillsDir, i))
	}
	got := collectUnsaved(t, w, "", nil)
	if u := got[BotSkillsDir+"/triage/data/1000.txt"]; len(got) != 1 || u.Reason != "too_many" || u.More != 4 || u.Kept == "" {
		t.Errorf("reported %+v, want the first past the limit and 4 more", got)
	}
}

// The same content left again is kept once, and other content never takes its place.
func TestTheSameUnsavedContentIsKeptOnce(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	dir := filepath.Join(w.BotsDir, testBotID)
	one, two := strings.Repeat("1", BotFileMaxBytes+1), strings.Repeat("2", BotFileMaxBytes+1)
	keep := func(content string) string {
		t.Helper()
		writeBot(t, content, dir, "MEMORY.md")
		return collectUnsaved(t, w, "", nil)["MEMORY.md"].Kept
	}
	a := keep(one)
	if b := keep(two); a == b || a == "" || keep(one) != a || readBot(t, a) != one || readBot(t, b) != two {
		t.Fatalf("kept at %q and %q, want a place each", a, b)
	}
	writeBot(t, "the bot's own edit of the copy", a)
	if again := keep(one); again == a || readBot(t, again) != one || readBot(t, a) != "the bot's own edit of the copy" {
		t.Errorf("kept at %q again, over the bot's edit", again)
	}
}

// A turn canceled, or whose collect never ran, leaves its file to the next layout: that keeps it too,
// and so does a gate's refresh of a routine's folder.
func TestTheNextLayoutKeepsWhatNoCollectSaw(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	note, page := BotFile{Path: "MEMORY.md", Content: "saved"}, BotFile{Path: "pages/a.md", Content: "saved"}
	start := func(files ...BotFile) string {
		t.Helper()
		dir, err := w.prepareBotDir(botLane{testBotID, testLane}, BotTurnStartArgs{TurnID: testTurnID, Files: files})
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	left := func(s string) string { return strings.Repeat(s, BotFileMaxBytes+1) }
	dir := start(note, page)
	writeBot(t, left("a"), dir, note.Path)
	writeBot(t, left("b"), dir, page.Path)
	start(note) // the page was deleted on the server
	writeBot(t, left("c"), dir, note.Path)
	if err := w.refreshBotDir(dir, BotGateRunArgs{Files: []BotFile{{Path: note.Path, Content: "changed"}}, AfterTurn: testTurnID}); err != nil {
		t.Fatal(err)
	}
	writeBot(t, left("d"), dir, note.Path)
	if err := w.refreshBotDir(dir, BotGateRunArgs{Files: []BotFile{page}, AfterTurn: testTurnID}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"a", "b", "c", "d"} {
		if n := copiesOf(t, w.BotsDir, left(s)); n != 1 {
			t.Errorf("%d copies of what was left as %s, want it kept", n, s)
		}
	}
}

// A file that cannot even be read is moved aside as it is.
func TestAnUnreadableFileIsMovedAside(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	w := &Watcher{BotsDir: t.TempDir()}
	dir := filepath.Join(w.BotsDir, testBotID)
	writeBot(t, "locked", dir, "MEMORY.md")
	if err := os.Chmod(filepath.Join(dir, "MEMORY.md"), 0); err != nil {
		t.Fatal(err)
	}
	u := collectUnsaved(t, w, "", nil)["MEMORY.md"]
	if u.Reason != "unreadable" || u.Kept == "" {
		t.Fatalf("unsaved = %+v", u)
	}
	if err := os.Chmod(u.Kept, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readBot(t, u.Kept); got != "locked" {
		t.Errorf("kept %q", got)
	}
}

// A container goes with its turn, so what it could not save is kept in the bot's folder on the host, and
// the bot's next container has it at the path the collect named.
func TestAContainerTurnsUnsavedFilesReachItsNextContainer(t *testing.T) {
	t.Parallel()
	f := &fakeBotContainers{dir: t.TempDir()}
	w := &Watcher{RunContainers: f, BotsDir: t.TempDir()}
	big, logo := strings.Repeat("x", BotFileMaxBytes+1), BotSkillsDir+"/triage/logo.png"
	writeBot(t, big, f.dir, "MEMORY.md")
	writeBot(t, "\x89PNG\x00", f.dir, logo)
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testTurnID, Container: true})
	res, err := w.Execute(t.Context(), Command{ID: "c", Kind: BotWorkspaceCollectKind, Args: args})
	if err != nil || len(f.removed) != 1 {
		t.Fatalf("collect: %v, removed %v", err, f.removed)
	}
	got := unsavedOf(t, res)
	f.dir = t.TempDir() // the next turn's container
	f.paseoErr = errors.New("no daemon")
	if _, _, err := w.startInBotContainer(t.Context(), Command{ID: "s"}, BotTurnStartArgs{BotID: testBotID, TurnID: testLaneTurn, Container: &BotContainerSpec{}}, f, f, newBotStartClock()); err == nil {
		t.Fatal("the fake container has no daemon, and yet the turn started")
	}
	for p, want := range map[string]string{"MEMORY.md": big, logo: "\x89PNG\x00"} {
		rel, ok := strings.CutPrefix(got[p].Kept, "/work/bot/")
		if !ok || readBot(t, f.dir, rel) != want {
			t.Errorf("%s = %+v, want it at that path in the next container", p, got[p])
		}
	}
}

// A new file beside a SKILL.md that was left in place, though nothing is wrong with it, is kept when a later
// turn or gate brings another version of it, and not when it brings the same.
func TestANewSkillFileLeftInPlaceOutlivesAnotherVersion(t *testing.T) {
	t.Parallel()
	for reason, fill := range map[string]struct {
		files, size int
	}{"collect_full": {33, BotFileMaxBytes}, "too_many": {botMaxSkillFiles + 1, 10}} {
		for _, gate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, gate %v", reason, gate), func(t *testing.T) {
				t.Parallel()
				w := &Watcher{BotsDir: t.TempDir()}
				start := func(files ...BotFile) string {
					t.Helper()
					dir, err := w.prepareBotDir(botLane{testBotID, testLane}, BotTurnStartArgs{TurnID: testTurnID, Files: files})
					if err != nil {
						t.Fatal(err)
					}
					return dir
				}
				dir := start()
				var last, content string
				for i := range fill.files {
					last = fmt.Sprintf("%s/triage/data/%04d.txt", BotSkillsDir, i)
					content = fmt.Sprintf("%04d", i) + strings.Repeat("x", fill.size-4)
					writeBot(t, content, dir, last)
				}
				u := collectUnsaved(t, w, testLane, nil)[last]
				if u.Reason != reason || !u.InPlace || u.SHA256 != sha256Hex(content) || readBot(t, u.Kept) != content {
					t.Fatalf("collect says %+v, want it left in place as %s", u, reason)
				}
				lay := func(content string) {
					t.Helper()
					f := BotFile{Path: last, Content: content}
					if !gate {
						start(f)
					} else if err := w.refreshBotDir(dir, BotGateRunArgs{Files: []BotFile{f}, AfterTurn: testTurnID}); err != nil {
						t.Fatal(err)
					}
				}
				lay(content)
				if n := copiesOf(t, w.BotsDir, content); n != 1 {
					t.Errorf("%d copies after the same content was sent, want the file alone", n)
				}
				if err := os.Remove(filepath.Join(dir, botSkillNote)); err != nil { // as before it was ever sent
					t.Fatal(err)
				}
				lay("short\n")
				lay("shorter\n")
				if got := readBot(t, dir, last); got != "shorter\n" {
					t.Errorf("the folder has %q, want what was sent", got)
				}
				if n := copiesOf(t, w.BotsDir, content); n != 1 {
					t.Errorf("%d copies of what was left, want it kept", n)
				}
				if n := copiesOf(t, w.BotsDir, "short\n"); n != 0 {
					t.Errorf("%d copies of a version that was sent, want none", n)
				}
			})
		}
	}
}
