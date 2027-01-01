package bot

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A turn's start carries at most the files and bytes a host takes, companion skill files dropped
// first, and names those so the host keeps its copies.
func TestStartSendsCompanionSkillFilesLastAndNamesTheRest(t *testing.T) {
	t.Parallel()
	const skills = hostclient.BotSkillsDir
	for name, c := range map[string]struct {
		insert   string // rows of (path, content)
		keepFile bool   // the host takes keepFiles
		omitted  int
	}{
		"count":      {`SELECT '` + skills + `/triage/data/' || i || '.txt', 'x' FROM generate_series(1, 2100) i`, true, 2100 - (hostclient.BotMaxFiles - 8)},
		"bytes":      {`SELECT '` + skills + `/triage/data/' || i || '.txt', repeat('x', 256 << 10) FROM generate_series(1, 60) i`, true, 60 - 47},
		"older host": {`SELECT '` + skills + `/triage/data/' || i || '.txt', 'x' FROM generate_series(1, 2100) i`, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.bot(f.ann, "example-bot")
			f.exec(`UPDATE hosts SET features = CASE WHEN $1 THEN ARRAY['bot_keep_files'] ELSE '{}' END`, c.keepFile)
			f.exec(`INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class, revision, updated_by)
				SELECT $1, $2, path, content, encode(sha256(convert_to(content, 'UTF8')), 'hex'), 'bot', 1, 'seed' FROM (`+c.insert+`
					UNION ALL SELECT unnest(ARRAY['USER.md', 'memory/2026-12-20.md', 'pages/plan.md', 'state/seen.json', '`+hostclient.BotSkillPath("triage")+`']), '{}') x(path, content)`, f.ann, b.ID)
			m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Hello")
			if err != nil {
				t.Fatal(err)
			}
			f.pass()
			_, args := f.turnStartArgs(t, m.TurnID)
			raw, _ := json.Marshal(args)
			if _, err := hostclient.ParseCommand(hostclient.BotTurnStartKind, raw); err != nil {
				t.Fatalf("the host refuses the start: %v", err)
			}
			sent := map[string]bool{}
			for _, file := range args.Files {
				sent[file.Path] = true
			}
			for _, p := range []string{"SOUL.md", "AGENTS.md", "MEMORY.md", "USER.md", "memory/2026-12-20.md", "pages/plan.md", "state/seen.json", hostclient.BotSkillPath("triage")} {
				if !sent[p] {
					t.Errorf("%s was not sent", p)
				}
			}
			if len(args.KeepFiles) != c.omitted || slices.ContainsFunc(args.KeepFiles, func(p string) bool { return sent[p] }) {
				t.Errorf("%d files sent and %d named to keep, want %d, none of them sent", len(args.Files), len(args.KeepFiles), c.omitted)
			}
		})
	}
}
