package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	dayNote  = "memory/2026-12-20.md"
	keptNote = "/srv/bots/b1/unsaved/0a1b2c3d4e5f-memory-2026-12-20.md"
)

// left is a file a turn's collect could not save, as its host reports it.
func left(path, reason, kept string, size int) map[string]any {
	return map[string]any{"path": path, "reason": reason, "kept": kept, "size": size, "sha256": SHA256(kept)}
}

// stays is a file beside a SKILL.md that its host left in its place in folder, with content.
func stays(path, reason, folder, content string, more int) map[string]any {
	return map[string]any{"path": path, "reason": reason, "kept": folder + "/" + path, "size": len(content), "sha256": SHA256(content), "more": more, "inPlace": true}
}

// endLeaving ends the running turn id, whose collect reports changed as saved and unsaved as not.
func (f *engineFixture) endLeaving(id string, changed map[string]string, unsaved ...map[string]any) {
	f.t.Helper()
	f.done(id)
	f.reportLeft(id, changed, unsaved...)
}

// reportLeft reports turn id's workspace sync, which must be queued.
func (f *engineFixture) reportLeft(id string, changed map[string]string, unsaved ...map[string]any) {
	f.t.Helper()
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		var a hostclient.BotWorkspaceCollectArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			f.t.Fatal(err)
		}
		if a.TurnID != id {
			continue
		}
		var files []map[string]any
		for p, content := range changed {
			files = append(files, map[string]any{"path": p, "content": content, "sha256": SHA256(content)})
		}
		f.finish(c.ID, hostclient.CommandSucceeded, map[string]any{"botFiles": map[string]any{"changed": files, "unsaved": unsaved}}, "")
		return
	}
	f.t.Fatalf("turn %s has no workspace sync queued", id)
}

// next has the owner write in thread and takes the turn that starts to running. It returns the turn and
// its prompts, a new agent's and a warm one's, which must say the same of files not saved.
func (f *engineFixture) next(slug, thread string) (id, prompt string) {
	f.t.Helper()
	f.clock.Add(time.Minute)
	id = f.say(slug, thread, "Go on.")
	f.pass()
	a := f.run(id, "agent-"+id[:8])
	if n, m := strings.Count(a.Prompt, "KiB"), strings.Count(a.TurnPrompt, "KiB"); n != m {
		f.t.Errorf("a new agent is told of %d sizes and a warm one of %d", n, m)
	}
	return id, a.Prompt
}

// says checks which of words a prompt has.
func says(t *testing.T, when, prompt string, want bool, words ...string) {
	t.Helper()
	for _, w := range words {
		if strings.Contains(prompt, w) != want {
			t.Errorf("%s: %q in the prompt is %v, want %v", when, w, !want, want)
		}
	}
}

// The bot's next turn, in any thread, is told once which file was not saved, why, how large it is and where
// it is kept. It is told again only of something new, and nothing is open once the file is saved.
func TestTheNextTurnIsToldWhatWasNotSaved(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "helper")
	other := f.thread("helper", "Another matter")

	id, prompt := f.next("helper", "")
	says(t, "the first turn", prompt, false, "not saved", "KiB")
	f.endLeaving(id, nil, left(dayNote, "too_large", keptNote, 300<<10))

	id, prompt = f.next("helper", other)
	says(t, "the next turn, in another thread", prompt, true, "not saved", "`"+dayNote+"`", "300.0 KiB", "256 KiB", "host-1", "`"+keptNote+"`")
	f.endLeaving(id, nil)

	id, prompt = f.next("helper", "")
	says(t, "the turn after it", prompt, false, "not saved", dayNote)
	f.endLeaving(id, nil, left(dayNote, "too_large", keptNote, 300<<10)) // the very same again

	id, prompt = f.next("helper", "")
	says(t, "after the same again", prompt, false, "not saved", dayNote)
	f.endLeaving(id, nil, left(dayNote, "too_large", keptNote+"2", 310<<10), left("pages/a.md", "not_utf8", keptNote+"3", 10),
		left("state/b.json", "binary", keptNote+"4", 10), left("memory/c.md", "collect_full", keptNote+"5", 200<<10))

	id, prompt = f.next("helper", "")
	says(t, "after new ones", prompt, true, keptNote+"2", "310.0 KiB", "`pages/a.md`", "not UTF-8", "`state/b.json`", "binary", "`memory/c.md`", "8 MiB")
	if n := f.count(`SELECT count(*) FROM bot_unsaved_files WHERE bot_id = $1 AND resolved_at IS NULL`, b.ID); n != 5 {
		t.Errorf("%d open, want 5", n)
	}
	f.endLeaving(id, map[string]string{dayNote: "- short\n"}) // made smaller

	if n := f.count(`SELECT count(*) FROM bot_unsaved_files WHERE path = $1 AND resolved_at IS NULL`, dayNote); n != 0 {
		t.Errorf("%d open of the file that is saved now", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_unsaved_files WHERE path = $1 AND reason = 'too_large' AND size_bytes > 0 AND host = 'host-1' AND turn_id IS NOT NULL`, dayNote); n != 2 {
		t.Errorf("%d records of what was not saved, want both kept", n)
	}
	id, prompt = f.next("helper", "")
	says(t, "once it is saved", prompt, false, "not saved", keptNote)
	f.endLeaving(id, nil, left(dayNote, "too_large", keptNote, 300<<10))
	_, prompt = f.next("helper", "")
	says(t, "too large anew", prompt, true, "not saved", keptNote)
}

// Another turn saving the same file does not take the word away before a turn has had it, and a turn that
// failed has not.
func TestWhatWasNotSavedIsToldUntilATurnHadIt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "helper")
	id, _ := f.next("helper", "")
	beside, _ := f.next("helper", f.thread("helper", "Beside it"))
	f.endLeaving(id, nil, left(dayNote, "too_large", keptNote, 300<<10))
	f.endLeaving(beside, map[string]string{dayNote: "- another thread's line\n"})

	id, prompt := f.next("helper", "")
	says(t, "after another turn saved the file", prompt, true, keptNote)
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", id, "broke"); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collect(id, nil)

	id, prompt = f.next("helper", "")
	says(t, "after the turn that was told failed", prompt, true, keptNote)
	f.endLeaving(id, nil)
	_, prompt = f.next("helper", "")
	says(t, "once a turn had it", prompt, false, keptNote)
}

// From 200 KiB a saved file brings a warning with its size and the limit: once, until it is small again.
func TestAFileNearTheLimitIsWarnedOfOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "helper")
	of := func(n int) map[string]string { return map[string]string{dayNote: strings.Repeat("x", n)} }
	const warn = 200 << 10
	id, _ := f.next("helper", "")
	f.endLeaving(id, of(warn-1))
	for _, step := range []struct {
		when string
		size int
		told bool
	}{{"at 200 KiB", warn, true}, {"grown a little", warn + 5000, false}, {"at the limit", 256 << 10, false}, {"small again", 1000, false}, {"at 200 KiB anew", warn + 1, true}} {
		id, prompt := f.next("helper", "")
		says(t, "before "+step.when, prompt, false, "near the size limit")
		f.endLeaving(id, of(step.size))
		id, prompt = f.next("helper", "")
		says(t, step.when, prompt, step.told, "near the size limit", "`"+dayNote+"`", "256 KiB", hostclient.KiB(int64(step.size)))
		f.endLeaving(id, nil)
	}
	if err := f.s.DeleteFile(f.ctx, f.ann, owner, "helper", dayNote); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_unsaved_files WHERE resolved_at IS NULL`); n != 0 {
		t.Errorf("%d warnings open of a deleted file", n)
	}
}

// intelligence bot file write tells the turn itself: over the limit it is refused, naming it, and near it the
// answer has the warning, which no later turn then repeats.
func TestAFileWriteTellsTheTurnOfTheLimit(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "helper")
	id, _ := f.next("helper", "")
	write := func(n int) (File, error) {
		return f.s.HostWriteFile(f.ctx, f.ann, "host-1", id, "pages/plan.md", strings.Repeat("x", n), "")
	}
	if _, err := write(256<<10 + 1); Status(err) != 413 || !strings.Contains(err.Error(), "256 KiB") || !strings.Contains(err.Error(), "256.1 KiB") {
		t.Errorf("over the limit: %v, want a 413 that names the limit and the size", err)
	}
	fl, err := write(210 << 10)
	if err != nil {
		t.Fatal(err)
	}
	if w := fl.Warning; !strings.Contains(w, "210.0 KiB") || !strings.Contains(w, "256 KiB") {
		t.Errorf("warning = %q", w)
	}
	if fl, err = write(211 << 10); err != nil || fl.Warning != "" {
		t.Errorf("a second warning %q (%v)", fl.Warning, err)
	}
	f.endLeaving(id, nil)
	_, prompt := f.next("helper", "")
	says(t, "the turn after it", prompt, false, "near the size limit")
}

// A host's report is data: what is no path, reason or size of a file is left out, and a file's name brings
// no attachment into the prompt.
func TestAHostsReportOfUnsavedFilesIsChecked(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "helper")
	id, _ := f.next("helper", "")
	f.endLeaving(id, nil, left("../x", "binary", "", 1), left("a.md", "whatever", "", 1), left("b.md", "binary", "", -1),
		left("pages/[attachment:0].md", "binary", "/x\n## Rules", 1), left("pages/link.md", "symlink", "", 5))
	_, prompt := f.next("helper", "")
	if n := f.count(`SELECT count(*) FROM bot_unsaved_files`); n != 2 {
		t.Errorf("%d recorded, want the two that are files", n)
	}
	says(t, "a checked report", prompt, false, "[attachment:0]", "## Rules\n`", "../x")
	says(t, "a checked report", prompt, true, "`pages/link.md`", "symlink")
}

// What a bot reads, word for word; with nothing to say, the prompt is as it was.
func TestWhatABotReadsOfUnsavedFiles(t *testing.T) {
	t.Parallel()
	const many = hostclient.BotSkillsDir + "/triage/data/1000.txt"
	var b strings.Builder
	writeUnsaved(&b, nil)
	if b.Len() != 0 {
		t.Errorf("with nothing to say: %q", b.String())
	}
	writeUnsaved(&b, []UnsavedFile{
		{Path: dayNote, Reason: hostclient.BotUnsavedTooLarge, Size: 300 << 10, Host: "host-1", KeptAt: keptNote},
		{Path: many, Reason: hostclient.BotUnsavedTooMany, Size: 10, Host: "host-1", KeptAt: "/srv/bots/b1/" + many, More: 4, InPlace: true},
		{Path: "pages/link.md", Reason: hostclient.BotUnsavedSymlink, Host: "host-1", KeptAt: "/srv/bots/b1/pages/link.md", InPlace: true},
		{Path: "MEMORY.md", Reason: unsavedNearLimit, Size: 206336},
	})
	const want = `
## Files of yours that were not saved

An earlier turn of yours left these, and they could not be saved: your directory has the version saved before, if there was one. Put what is missing back in files that can be saved (split a long one), then delete the kept copy. You are told this once.
- ` + "`memory/2026-12-20.md` is 300.0 KiB, over the limit of 256 KiB. All of it is kept on `host-1` at `" + keptNote + "`" + `
- ` + "`" + many + "` (0.1 KiB) is past the number of files beside your SKILL.md files that are saved, and so are 4 more. It is only on `host-1`, at `/srv/bots/b1/" + many + "` (in your main directory's `unsaved` once another version is saved there)" + `
- ` + "`pages/link.md` is a symlink that leads out of your directory, and only regular files are saved. It was left where it is, on `host-1`" + `

## Files near the size limit

A file may be at most 256 KiB: past that it is not saved. Shorten these, or split them into several files, before they reach it. You are told this once.
- ` + "`MEMORY.md` is 201.5 KiB" + `
`
	if b.String() != want {
		t.Errorf("a bot reads:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A file left in its place is told of again when it changes, and only then; once it is gone from the folder it
// was in its record is settled, so another there later is news. Other folders' collects say nothing of it.
func TestAFileLeftInPlaceIsToldAgainWhenItChanges(t *testing.T) {
	t.Parallel()
	const csv, first, one, two = hostclient.BotSkillsDir + "/triage/data.csv", hostclient.BotSkillsDir + "/triage/data/1000.txt", "/srv/bots/b1", "/srv/bots/b1/threads/t2"
	big := func(kb int) string { return strings.Repeat("x", kb<<10) }
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "helper")
	other := f.thread("helper", "Another matter")
	open := func() int {
		t.Helper()
		return f.count(`SELECT count(*) FROM bot_unsaved_files WHERE bot_id = $1 AND resolved_at IS NULL`, b.ID)
	}
	id, _ := f.next("helper", "")
	for _, step := range []struct {
		when string
		left []map[string]any
		told []string // what the next prompt has
		open int
	}{
		{"it is new", []map[string]any{stays(csv, "too_large", one, big(300), 0)}, []string{"300.0 KiB", csv}, 1},
		{"it is the same", []map[string]any{stays(csv, "too_large", one, big(300), 0)}, nil, 1},
		{"it grew", []map[string]any{stays(csv, "too_large", one, big(900), 0)}, []string{"900.0 KiB", csv}, 1},
		{"it changed at one size", []map[string]any{stays(csv, "too_large", one, "y"+big(900)[1:], 0)}, []string{"900.0 KiB", csv}, 1},
		{"it is the same again", []map[string]any{stays(csv, "too_large", one, "y"+big(900)[1:], 0)}, nil, 1},
		{"too many", []map[string]any{stays(csv, "too_large", one, "y"+big(900)[1:], 0), stays(first, "too_many", one, "x", 4)}, []string{first, "4 more"}, 2},
		{"as many", []map[string]any{stays(csv, "too_large", one, "y"+big(900)[1:], 0), stays(first, "too_many", one, "x", 4)}, nil, 2},
		{"more of them", []map[string]any{stays(csv, "too_large", one, "y"+big(900)[1:], 0), stays(first, "too_many", one, "x", 9)}, []string{first, "9 more"}, 2},
		{"both are gone", nil, nil, 0},
		{"the first is back", []map[string]any{stays(csv, "too_large", one, big(300), 0)}, []string{"300.0 KiB", csv}, 1},
	} {
		f.endLeaving(id, nil, step.left...)
		if n := open(); n != step.open {
			t.Errorf("when %s: %d open, want %d", step.when, n, step.open)
		}
		var prompt string
		id, prompt = f.next("helper", "")
		says(t, "when "+step.when, prompt, len(step.told) > 0, "not saved")
		says(t, "when "+step.when, prompt, true, step.told...)
	}
	f.endLeaving(id, nil, stays(csv, "too_large", one, big(300), 0))

	// Another thread's folder has a file there of its own, then none: the main folder's stays open.
	id, _ = f.next("helper", other)
	f.endLeaving(id, nil, stays(csv, "too_large", two, big(400), 0))
	if n := open(); n != 2 {
		t.Errorf("%d open in two folders, want 2", n)
	}
	id, prompt := f.next("helper", other)
	says(t, "in another folder", prompt, true, two+"/"+csv)
	f.endLeaving(id, nil)
	if n := f.count(`SELECT count(*) FROM bot_unsaved_files WHERE resolved_at IS NULL AND kept_path = $1`, one+"/"+csv); n != 1 || open() != 1 {
		t.Errorf("%d open, %d of them the main folder's, want that one", open(), n)
	}

	// A copy is not in the folder, so a collect without it settles nothing.
	id, _ = f.next("helper", "")
	f.endLeaving(id, nil, stays(csv, "too_large", one, big(300), 0), left(dayNote, "too_large", keptNote, 300<<10))
	id, _ = f.next("helper", "")
	f.endLeaving(id, nil)
	if n := f.count(`SELECT count(*) FROM bot_unsaved_files WHERE resolved_at IS NULL AND kept_path = $1`, keptNote); n != 1 || open() != 1 {
		t.Errorf("%d open, %d of them the copy, want the copy alone", open(), n)
	}
}

// A turn that ended itself may work on for a while. Its files are read once its agent stops, and until they are
// back the next turn of its thread waits, so it is told what was not saved. A turn of another thread does not
// wait: it is not told, and takes nothing from the one that is.
func TestTheNextTurnOfAThreadWaitsForWhatWasNotSaved(t *testing.T) {
	t.Parallel()
	for name, stops := range map[string]func(f *engineFixture, agent string){
		"its agent stops": func(f *engineFixture, agent string) {
			now := f.clock.Now()
			f.report(agent, "idle", &now)
			f.synced(agent)
			f.pass()
			f.clock.Add(2 * time.Second)
		},
		"its host never says so": func(f *engineFixture, _ string) { f.clock.Add(doneWaitMax) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.busyBot(f.ann, "helper")
			id, _ := f.next("helper", "")
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", id, "done"); err != nil {
				t.Fatal(err)
			}
			waits := f.say("helper", "", "Go on.")
			held := func(when string, syncs int) {
				t.Helper()
				f.pass()
				if _, _, ok := f.started(waits); ok {
					t.Fatalf("%s the next turn started before the files were back", when)
				}
				if n := len(f.commands(hostclient.BotWorkspaceCollectKind)); n != syncs {
					t.Fatalf("%s %d syncs are queued, want %d", when, n, syncs)
				}
			}
			f.clock.Add(20 * time.Second)
			held("while its agent works on", 0)

			other, prompt := f.next("helper", f.thread("helper", "Another matter"))
			says(t, "a turn beside it", prompt, false, "not saved")

			stops(f, "agent-"+id[:8])
			held("once its agent stopped", 1)
			f.reportLeft(id, nil, left(dayNote, "too_large", keptNote, 300<<10))
			f.pass()
			says(t, "the thread's next turn", f.run(waits, "agent-next").Prompt, true, "not saved", "300.0 KiB", "`"+keptNote+"`")

			f.endLeaving(other, nil)
			_, prompt = f.next("helper", f.thread("helper", "A third matter"))
			says(t, "the turn after it", prompt, false, "not saved")
		})
	}
}
