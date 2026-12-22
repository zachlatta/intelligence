package bot

import (
	"encoding/json"
	"strings"
	"testing"
)

// What two turns at once do to one state file, which a routine's gate may read at any time: it is
// valid JSON after each of them ends, whatever they wrote and whichever ends first. The valid version
// wins over a broken one; of two values for one key, the one saved first wins. What does not is kept
// under conflicts/ and the bot is told.
func TestTwoTurnsEditingAStateFileAlwaysLeaveValidJSON(t *testing.T) {
	t.Parallel()
	const p, base = "state/seen.json", `{"cursor": 5, "seen": {"a": 1}}`
	for name, c := range map[string]struct {
		base, first, second string
		want                string // the file once both have ended
		kept                string // what is under conflicts/ ("" when nothing had to be)
		kind                string
	}{
		"different keys": {base: base, first: `{"cursor": 6, "seen": {"a": 1}}`, second: `{"cursor": 5, "seen": {"a": 1, "b": 2}}`,
			want: `{"cursor": 6, "seen": {"a": 1, "b": 2}}`},
		"the same key": {base: base, first: `{"cursor": 6, "seen": {"a": 1}}`, second: `{"cursor": 7, "seen": {"a": 1}}`,
			want: `{"cursor": 6, "seen": {"a": 1}}`, kept: `{"cursor": 7, "seen": {"a": 1}}`, kind: conflictBothEdited},
		"the same key, further down": {base: base, first: `{"cursor": 5, "seen": {"a": 2}}`, second: `{"cursor": 5, "seen": {"a": 3}}`,
			want: `{"cursor": 5, "seen": {"a": 2}}`, kept: `{"cursor": 5, "seen": {"a": 3}}`, kind: conflictBothEdited},
		"the second is broken": {base: base, first: `{"cursor": 6, "seen": {"a": 1}}`, second: `{"cursor": 7, "seen": {"a"`,
			want: `{"cursor": 6, "seen": {"a": 1}}`, kept: `{"cursor": 7, "seen": {"a"`, kind: conflictBrokenJSON},
		"the first is broken": {base: base, first: `{"cursor": 7, "seen": {"a"`, second: `{"cursor": 6, "seen": {"a": 1}}`,
			want: `{"cursor": 6, "seen": {"a": 1}}`, kept: `{"cursor": 7, "seen": {"a"`, kind: conflictBrokenJSON},
		"a new file the first made broken":  {first: `{"n": `, second: `{"n": 1}`, want: `{"n": 1}`, kept: `{"n": `, kind: conflictBrokenJSON},
		"a new file the second made broken": {first: `{"n": 1}`, second: `{"n": `, want: `{"n": 1}`, kept: `{"n": `, kind: conflictBrokenJSON},
	} {
		for _, goalFirst := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", chat first", true: ", goal first"}[goalFirst], func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.laneHosts()
				f.busyBot(f.ann, "chief")
				if c.base != "" {
					if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", p, c.base, ""); err != nil {
						t.Fatal(err)
					}
				}
				_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
				chat := f.say("chief", "", "Note this down.")
				f.pass()
				f.run(chat, "agent-chat")
				turns := []string{chat, round}
				if goalFirst {
					turns = []string{round, chat}
				}
				f.end(turns[0], map[string]string{p: c.first})
				if got := f.file("chief", p); c.base != "" && !json.Valid([]byte(got)) {
					t.Errorf("after the first turn it is %s", got)
				}
				f.end(turns[1], map[string]string{p: c.second})
				if got := f.file("chief", p); !sameJSON([]byte(got), []byte(c.want)) {
					t.Errorf("it is %s, want %s", got, c.want)
				}
				var stored, kind string
				if n := f.count(`SELECT count(*) FROM bot_file_conflicts`); c.kept == "" {
					if n != 0 {
						t.Errorf("%d conflicts, want none", n)
					}
					return
				} else if n != 1 {
					t.Fatalf("%d conflicts, want 1", n)
				}
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT stored_path, kind FROM bot_file_conflicts`).Scan(&stored, &kind); err != nil {
					t.Fatal(err)
				}
				if got := f.file("chief", stored); got != c.kept || kind != c.kind {
					t.Errorf("kept %q as %s, want %q as %s", got, kind, c.kept, c.kind)
				}
				next := f.say("chief", "", "Next?")
				f.pass()
				if _, a, ok := f.started(next); !ok || !strings.Contains(a.TurnPrompt, stored) {
					t.Errorf("the next turn (started %v) is not told of %s", ok, stored)
				}
			})
		}
	}
}

// The command line of a turn refuses to put broken JSON over valid, and puts valid JSON over what
// someone broke meanwhile.
func TestATurnsFileWriteLeavesValidJSON(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	const p = "state/seen.json"
	put := func(c string) {
		t.Helper()
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", p, c, ""); err != nil {
			t.Fatal(err)
		}
	}
	put(`{"n": 1}`)
	chat := f.say("chief", "", "Note this down.")
	f.pass()
	f.run(chat, "agent-chat")
	write := func(c string) error {
		_, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", chat, p, c, "")
		return err
	}
	if err := write(`{"n": `); Status(err) != 400 {
		t.Errorf("a broken write: %v, want it refused", err)
	}
	if got := f.file("chief", p); got != `{"n": 1}` {
		t.Errorf("it is %s", got)
	}
	put(`{"n": oops`)
	if err := write(`{"n": 2}`); err != nil {
		t.Errorf("a valid write over a broken file: %v", err)
	}
	if got := f.file("chief", p); got != `{"n": 2}` {
		t.Errorf("it is %s", got)
	}
}
