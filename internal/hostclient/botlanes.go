package hostclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Lanes (README, Bots: Lanes): a turn with a LaneID runs in <BotsDir>/<bot id>/threads/<lane id>, a
// folder like the bot's main one with its own bot files, .turn and agent, so turns of different
// threads and routines run at once. It is under the bot's folder because agent sessions are matched
// to their bot by /intelligence/bots/<bot id> in their directory. What the bot keeps in its main
// folder that is not a bot file (a skill's scripts, a clone, data) is linked into it.
const (
	botLanesDir       = "threads"
	botSharedLink     = "shared" // in a lane's folder: the bot's main folder
	botLaneLabel      = "intelligence.bot-lane"
	botAgentTurns     = ".turns"            // <agent id>: the turn that agent serves, for `intelligence bot`
	BotTurnKeys       = ".turn-keys"        // <turn id>: the key that proves a request is that turn's (Command.BotTurnKey)
	botFilesNote      = ".files.json"       // {path: sha256} of the bot files last written there
	botSkillNote      = ".skill-files.json" // {path: sha256} of the companion skill files the server sent (noteSkillFiles)
	botAgentTurnsKept = 7 * 24 * time.Hour
)

// botLane is a command's folder: its lane's, or with none the bot's main one.
type botLane struct{ bot, lane string }

// key is what the relay's route and gateway token for its turn are kept under: the bot's id in its
// main folder, else a UUID made of the bot's and the lane's, since bots at work in one comms topic
// have the topic as their lane. It is a UUID in the place of the bot's, which Paseo, the relay and the
// provider wrapper of any version take.
func (l botLane) key() string {
	if l.lane == "" {
		return l.bot
	}
	h := sha256Hex(l.bot + "/" + l.lane)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// turnOnDisk is the turn the .turn files under botsDir name for a relay route's key, "" for none. An
// agent started before key named the bot has its lane's id alone as its route, which is followed only
// while one bot has that lane.
func turnOnDisk(botsDir, key string) string {
	read := func(elem ...string) string {
		raw, err := os.ReadFile(filepath.Join(append(append([]string{botsDir}, elem...), botTurnFile)...))
		if turn := strings.TrimSpace(string(raw)); err == nil && botUUIDRe.MatchString(turn) {
			return turn
		}
		return ""
	}
	if turn := read(key); turn != "" {
		return turn
	}
	dirs, err := filepath.Glob(filepath.Join(botsDir, "*", botLanesDir, "*"))
	if err != nil {
		return ""
	}
	var byLane []string
	for _, dir := range dirs {
		l := botLane{filepath.Base(filepath.Dir(filepath.Dir(dir))), filepath.Base(dir)}
		if l.key() == key {
			return read(l.bot, botLanesDir, l.lane)
		}
		if l.lane == key {
			if turn := read(l.bot, botLanesDir, l.lane); turn != "" {
				byLane = append(byLane, turn)
			}
		}
	}
	if len(byLane) == 1 {
		return byLane[0]
	}
	return ""
}

func checkBotLane(kind, id string) error {
	if id != "" && !botUUIDRe.MatchString(id) {
		return fmt.Errorf("%s: laneId is a thread's or routine's lower-case UUID", kind)
	}
	return nil
}

// ownDir checks that dir is a real directory, never a symlink, so nothing written there lands
// elsewhere, and makes it (0700) if missing.
func ownDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("bot directory %s is a symlink or not a directory", dir)
	}
	if st.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// botDir is l's folder, made if missing.
func (w *Watcher) botDir(l botLane) (string, error) {
	root, err := w.botsDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	dir := filepath.Join(root, l.bot)
	if err := ownDir(dir); err != nil || l.lane == "" {
		return dir, err
	}
	for _, name := range []string{botLanesDir, l.lane} {
		dir = filepath.Join(dir, name)
		if err := ownDir(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// existingBotDir is l's folder, or "" when there is none.
func (w *Watcher) existingBotDir(l botLane) (string, error) {
	root, err := w.botsDir()
	if err != nil {
		return "", err
	}
	names := []string{l.bot}
	if l.lane != "" {
		names = append(names, botLanesDir, l.lane)
	}
	dir := root
	for _, name := range names {
		dir = filepath.Join(dir, name)
		st, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			return "", fmt.Errorf("bot directory %s is a symlink or not a directory", dir)
		}
	}
	return dir, nil
}

// lockBotDir holds dir for writing its bot files, and answers with the unlock: a routine's gate and
// its turn may both come to write them.
func (w *Watcher) lockBotDir(dir string) func() {
	m, _ := w.botDirLocks.LoadOrStore(dir, &sync.Mutex{})
	mu := m.(*sync.Mutex) //nolint:forcetypeassert // the map holds nothing else
	mu.Lock()
	return mu.Unlock
}

// prepareBotDir gives l's folder turn's files and makes it turn's.
func (w *Watcher) prepareBotDir(l botLane, a BotTurnStartArgs) (string, error) {
	dir, err := w.botDir(l)
	if err != nil {
		return "", err
	}
	defer w.lockBotDir(dir)()
	if l.lane != "" {
		if err := unlinkShared(dir); err != nil {
			return "", err
		}
	}
	if err := materializeBotFiles(dir, a.Files, a.KeepFiles); err != nil {
		return "", err
	}
	if err := materializeImages(dir, a.Attachments); err != nil {
		return "", err
	}
	if l.lane != "" {
		if err := linkShared(dir); err != nil {
			return "", err
		}
		if err := writeFilesNote(dir, a.Files); err != nil {
			return "", err
		}
	}
	return dir, writeBotFile(dir, botTurnFile, a.TurnID+"\n")
}

// refreshBotDir brings the bot files of a routine's folder up to date before its gate runs. Only what
// changed on the server since they were last written there is, so what an earlier gate wrote (what it
// has seen) stays; and nothing is once a turn newer than a.AfterTurn has the folder.
func (w *Watcher) refreshBotDir(dir string, a BotGateRunArgs) error {
	defer w.lockBotDir(dir)()
	if cur, err := os.ReadFile(filepath.Join(dir, botTurnFile)); err == nil && strings.TrimSpace(string(cur)) != a.AfterTurn {
		return nil
	}
	if err := unlinkShared(dir); err != nil {
		return err
	}
	had := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(dir, botFilesNote)); err == nil {
		_ = json.Unmarshal(b, &had) // unreadable: everything is written again
	}
	synced := notedSkillFiles(dir)
	for _, f := range a.Files {
		if had[f.Path] != sha256Hex(f.Content) {
			if err := keepNeverSent(dir, f.Path, f.Content, synced); err != nil {
				return err
			}
			if err := writeBotFile(dir, f.Path, f.Content); err != nil {
				return err
			}
		}
		delete(had, f.Path)
	}
	for p := range had { // deleted on the server
		if BotFilePath(p) != nil || slices.Contains(a.KeepFiles, p) {
			continue
		}
		full, err := safeBotPath(dir, p)
		if err != nil {
			return err
		}
		if err := keepIfUnsavable(dir, p); err != nil {
			return err
		}
		if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := linkShared(dir); err != nil {
		return err
	}
	noted := notedSkillFiles(dir)
	for _, f := range a.Files {
		if BotSkillCompanion(f.Path) {
			noted[f.Path] = sha256Hex(f.Content)
		}
	}
	if err := noteSkillFiles(dir, noted); err != nil {
		return err
	}
	return writeFilesNote(dir, a.Files)
}

func writeFilesNote(dir string, files []BotFile) error {
	note := map[string]string{}
	for _, f := range files {
		note[f.Path] = sha256Hex(f.Content)
	}
	b, err := json.Marshal(note)
	if err != nil {
		return err
	}
	return writeBotFile(dir, botFilesNote, string(b))
}

// noteAgentTurn records that agent serves turn from now on, so an agent left from another turn of
// the folder never acts as this one, and drops notes past botAgentTurnsKept.
func noteAgentTurn(dir, agent, turn string) error {
	if agent == "" || strings.HasPrefix(agent, ".") || strings.ContainsAny(agent, "/\\") {
		return nil
	}
	if err := writeBotFile(dir, botAgentTurns+"/"+agent, turn+"\n"); err != nil {
		return err
	}
	es, err := os.ReadDir(filepath.Join(dir, botAgentTurns))
	if err != nil {
		return err
	}
	for _, e := range es {
		if st, err := e.Info(); err == nil && e.Name() != agent && time.Since(st.ModTime()) > botAgentTurnsKept {
			_ = os.Remove(filepath.Join(dir, botAgentTurns, e.Name()))
		}
	}
	return nil
}

// noteTurnKey keeps key, which proves that a request is from turn, where only the bot's own folder has it, for
// `intelligence bot` to show. A server from before keys sends none.
func noteTurnKey(dir, turn, key string) error {
	if key == "" {
		return nil
	}
	if err := writeBotFile(dir, BotTurnKeys+"/"+turn, key+"\n"); err != nil {
		return err
	}
	es, err := os.ReadDir(filepath.Join(dir, BotTurnKeys))
	if err != nil {
		return err
	}
	for _, e := range es {
		if st, err := e.Info(); err == nil && e.Name() != turn && time.Since(st.ModTime()) > botAgentTurnsKept {
			_ = os.Remove(filepath.Join(dir, BotTurnKeys, e.Name()))
		}
	}
	return nil
}

// sharedLevels are the directories of a bot's folder that mix bot files with others of the bot's
// own: they are real in every lane, and what else they hold is linked one by one.
func sharedLevels(main string) []string {
	out := []string{"", "memory", "pages", "state", BotSkillsDir}
	es, _ := os.ReadDir(filepath.Join(main, BotSkillsDir))
	for _, e := range es {
		skill := BotSkillsDir + "/" + e.Name()
		if !e.IsDir() || !skillDir(skill) {
			continue
		}
		out = append(out, skill)
		sub, _ := os.ReadDir(filepath.Join(main, BotSkillsDir, e.Name()))
		for _, s := range sub {
			if rel := skill + "/" + s.Name(); s.IsDir() && skillDir(rel) {
				out = append(out, rel)
			}
		}
	}
	return out
}

// skillDir reports whether rel is a skill's directory, or one directly in it: those hold bot files.
func skillDir(rel string) bool {
	n := strings.Count(rel, "/")
	return (n == 1 || n == 2) && strings.HasPrefix(rel, BotSkillsDir+"/") && BotFilePath(rel) == nil
}

// BotSkillCompanion reports whether rel is at the path of a text file beside a skill's SKILL.md.
func BotSkillCompanion(rel string) bool {
	kind, _ := BotWorkspaceKind(rel)
	return kind == "skill" && (strings.Count(rel, "/") != 2 || !strings.HasSuffix(rel, "/SKILL.md"))
}

// notedSkillFiles are the companion skill files of dir that the server sent, each with the SHA-256
// it was last sent with. One a collect reported is not among them: only a turn that sends it back
// shows that the server got the report.
func notedSkillFiles(dir string) map[string]string {
	noted := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(dir, botSkillNote)); err == nil && json.Unmarshal(b, &noted) != nil {
		return map[string]string{} // unreadable: every file is kept, and collected again
	}
	return noted
}

// noteSkillFiles records noted as dir's notedSkillFiles. A host kept companion files to itself before
// they were synced, and still does a binary or a large one: only one noted here is removed when a
// turn does not send it (materializeBotFiles).
func noteSkillFiles(dir string, noted map[string]string) error {
	if len(noted) == 0 {
		if err := os.Remove(filepath.Join(dir, botSkillNote)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(noted)
	if err != nil {
		return err
	}
	return writeBotFile(dir, botSkillNote, string(b))
}

// notShared reports whether the entry at rel of the bot's main folder is its own there: its bot files
// and instructions, the state of its turns, its lanes and a repository of its own.
func notShared(rel string) bool {
	if _, ok := BotWorkspaceKind(rel); ok {
		return true
	}
	return slices.Contains([]string{"memory", "pages", "state", BotSkillsDir, botLanesDir, botTurnFile, botAgentTurns, BotTurnKeys, botFilesNote, botSkillNote, ".git", ".factory-scratch"}, rel) ||
		slices.Contains(BotInstructionShadows, rel) || strings.HasPrefix(filepath.Base(rel), ".write-")
}

// linkShared links what the bot's main folder holds beside its bot files into lane (the folder of
// one of its lanes) at the same paths, except where lane has its own, and the main folder itself at
// botSharedLink.
func linkShared(lane string) error {
	main := filepath.Dir(filepath.Dir(lane))
	link := func(target, rel string) error {
		if err := os.Symlink(target, filepath.Join(lane, filepath.FromSlash(rel))); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		return nil
	}
	if err := link(main, botSharedLink); err != nil {
		return err
	}
	synced := notedSkillFiles(main)
	for _, level := range sharedLevels(main) {
		st, err := os.Lstat(filepath.Join(main, filepath.FromSlash(level)))
		if err != nil || !st.IsDir() {
			continue
		}
		es, err := os.ReadDir(filepath.Join(main, filepath.FromSlash(level)))
		if err != nil {
			return err
		}
		for _, e := range es {
			rel := strings.TrimPrefix(level+"/"+e.Name(), "/")
			// A companion skill file the server never sent is the main folder's alone: not collected yet, or
			// one that cannot be (a binary). One it did is sent with the turn too, or was deleted.
			_, had := synced[rel]
			hostOnly := BotSkillCompanion(rel) && !had
			if e.IsDir() && skillDir(rel) || notShared(rel) && !hostOnly {
				continue
			}
			full, err := safeBotPath(lane, rel) // makes the directories on the way
			if err != nil {
				continue // the lane has something of its own there
			}
			if err := link(filepath.Join(main, filepath.FromSlash(rel)), rel); err != nil {
				return fmt.Errorf("link %s: %w", full, err)
			}
		}
	}
	return nil
}

// unlinkShared removes the links linkShared made in lane, so bot files are never written through one.
func unlinkShared(lane string) error {
	main := filepath.Dir(filepath.Dir(lane))
	for _, level := range sharedLevels(lane) {
		dir := filepath.Join(lane, filepath.FromSlash(level))
		if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
			continue
		}
		es, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range es {
			if e.Type()&fs.ModeSymlink == 0 {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if to, err := os.Readlink(p); err == nil && (to == main || strings.HasPrefix(to, main+string(filepath.Separator))) {
				if err := os.Remove(p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
