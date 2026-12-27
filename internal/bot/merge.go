package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Merging (README, Bots: Settling). Turns of one bot run at once, each on a copy of the bot's files
// taken when it started. What a turn did to a file that another turn, or the owner, saved
// meanwhile is merged with it (mergeFile). What cannot be merged is a conflict: the saved version
// stays, and the turn's is kept as a bot file under conflicts/ (bot_file_conflicts).

// Kinds of a conflict, as bot_file_conflicts.kind has them.
const (
	conflictBothEdited         = "both_edited"
	conflictEditedAfterDelete  = "edited_after_delete"
	conflictDeletedAfterEdit   = "deleted_after_edit"
	conflictBrokenJSON         = "broken_json"
	conflictsDir               = "conflicts"
	maxMergeEdits              = 2000 // line edits between two versions, past which they are not merged
	maxConflictsTold           = 20
	maxConflictFilePathSegment = 200
)

var dailyNoteRe = regexp.MustCompile(`^memory/\d{4}-\d{2}-\d{2}\.md$`)

// mergeFile is what the file at p becomes when saved and other were both made from base ("" for a
// file neither had). A daily note keeps the lines of both, always. JSON is merged by key, so it is
// never left invalid. Any other text is merged by line; both adding at one place keeps both, saved
// first. false: they changed the same thing two ways.
func mergeFile(p, base, saved, other string) (string, bool) {
	switch {
	case saved == other, other == base:
		return saved, true
	case saved == base:
		return other, true
	case dailyNoteRe.MatchString(p):
		return mergeLines(endLine(base), endLine(saved), endLine(other), keepBoth)
	case strings.HasSuffix(p, ".json"):
		out, ok := mergeJSON([]byte(base), []byte(saved), []byte(other))
		if !ok {
			return "", false
		}
		var b bytes.Buffer
		if json.Indent(&b, out, "", "  ") != nil {
			return "", false
		}
		return b.String() + "\n", true
	case base == "":
		return "", false // two files of one name, not two edits of one file
	}
	return mergeLines(base, saved, other, refuse)
}

// ownEdit is a turn's own version of the file at p from its two: wrote, which it saved with
// intelligence bot file write, and folder, its folder's copy when it ended, both made from start (""
// for a file that was not there). The copy may or may not have the save in it, and nothing says
// which. When it has most of what the save added, it was made from it and is the turn's version.
// Otherwise the two are put together line by line (ownLines): the folder's, the later one, wins only
// on what it changed itself. false: they cannot be put together without dropping something.
func ownEdit(p, start, wrote, folder string) (string, bool) {
	note := dailyNoteRe.MatchString(p)
	switch {
	case wrote == folder, folder == start:
		return wrote, true
	case wrote == start:
		return folder, true
	case strings.HasSuffix(p, ".json"):
		out, ok := overlayJSON([]byte(start), []byte(wrote), []byte(folder))
		if !ok || sameJSON(out, []byte(folder)) {
			return folder, ok
		}
		var b bytes.Buffer
		if json.Indent(&b, out, "", "  ") != nil {
			return "", false
		}
		return b.String() + "\n", true
	case start == "" && !note && p != "MEMORY.md": // a file it made whole, twice
		return folder, true
	case hasMostOf(start, wrote, folder):
		return folder, true
	case note:
		return mergeLines(endLine(start), endLine(wrote), endLine(folder), ownNote)
	}
	return mergeLines(endLine(start), endLine(wrote), endLine(folder), own)
}

// saysSomething: l is neither a heading nor a line without a word (a blank one, a rule). Two edits
// may well both add one of those.
func saysSomething(l string) bool {
	return !strings.HasPrefix(strings.TrimSpace(l), "#") && len(wordsOf(l)) > 0
}

// wordsOf splits l at anything but letters and digits, so punctuation and case tell no two apart.
func wordsOf(l string) []string {
	return strings.FieldsFunc(strings.ToLower(l), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
}

// hasMostOf reports whether folder has more than half of the lines wrote added to start, and none
// that wrote took out: then it was made from wrote.
func hasMostOf(start, wrote, folder string) bool {
	lines := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, l := range strings.Split(s, "\n") {
			if saysSomething(l) {
				m[strings.TrimSpace(l)] = true
			}
		}
		return m
	}
	was, saved, has := lines(start), lines(wrote), lines(folder)
	for l := range was {
		if !saved[l] && has[l] {
			return false
		}
	}
	added, kept := 0, 0
	for l := range saved {
		if !was[l] {
			added++
			if has[l] {
				kept++
			}
		}
	}
	return 2*kept > added
}

// ownLine is a line one of a turn's two edits put into a changed run of its base (ownLines).
type ownLine struct {
	text string
	at   int // its place: 2i+1 for (what replaced) base line i, 2i for one added before it
	hunk int // index into the edit's hunks
	nth  int // which of its hunk's lines
}

// ownHunk is one change of a run: base lines from to to became n lines.
type ownHunk struct{ from, to, n int }

// ownHunks is what lines, one edit of was, changed there: m is matchLines(was, lines).
func ownHunks(was, lines []string, m []int) ([]ownHunk, []ownLine) {
	hunks, out := []ownHunk{}, []ownLine{}
	bi, li := 0, 0
	for bi < len(was) || li < len(lines) {
		if bi < len(was) && m[bi] == li {
			bi, li = bi+1, li+1
			continue
		}
		be, le := bi, len(lines)
		for be < len(was) && m[be] < 0 {
			be++
		}
		if be < len(was) {
			le = m[be]
		}
		for k, l := range lines[li:le] {
			at := 2 * be // more lines than there were: added after them
			if bi+k < be {
				at = 2*(bi+k) + 1
			}
			out = append(out, ownLine{l, at, len(hunks), k})
		}
		hunks = append(hunks, ownHunk{bi, be, le - li})
		bi, li = be, le
	}
	return hunks, out
}

// ownLines puts together a run of base lines, was, that a turn's save (saved, sm) and its folder's
// copy (later, lm) both changed. A line of the base goes when either took it out. A line both added
// is there once. A line the save added stays, unless the later edit changed the same line of the
// base, or rewords it. false, unless keepAll: which line of the save the later edit changed is not
// clear.
func ownLines(was, saved, later []string, sm, lm []int, keepAll bool) ([]string, bool) {
	sh, s := ownHunks(was, saved, sm)
	_, l := ownHunks(was, later, lm)
	texts := func(ls []ownLine) []string {
		out := make([]string, len(ls))
		for i, x := range ls {
			out[i] = endLine(x.text)
		}
		return out
	}
	same, ok := matchLines(texts(s), texts(l)) // for each of s, the one of l that is it, or -1
	if !ok {
		return nil, false
	}
	shared := false // both added a line that says something: the later edit seems to know the save
	for i, to := range same {
		shared = shared || to >= 0 && saysSomething(s[i].text)
	}
	taken := make([]bool, len(l)) // the later line is one of the save's, or its new wording
	left := make([]int, len(sh))  // by hunk of the save: its lines the later edit does not have
	for i, to := range same {
		if !shared {
			same[i] = -1
		} else if to >= 0 {
			taken[to] = true
		}
		if same[i] < 0 {
			left[s[i].hunk]++
		}
	}

	var keep []int
	for i, x := range s {
		if same[i] >= 0 {
			continue
		}
		h := sh[x.hunk]
		changed := 0 // of the base lines the save replaced here, those the later edit changed too
		for b := h.from; b < h.to; b++ {
			if lm[b] < 0 {
				changed++
			}
		}
		drop := false
		switch replaced := h.to - h.from; {
		case changed == 0: // the save's alone, or added
		case h.n == replaced: // line for line
			drop = lm[h.from+x.nth] < 0
		case changed == replaced && left[x.hunk] <= replaced:
			drop = true
		case x.at == 2*h.to && lm[h.to-1] >= 0: // added after a line the later edit left
		case !keepAll:
			return nil, false
		}
		if !drop {
			for k, y := range l {
				if !taken[k] && rewords(x.text, y.text, shared) {
					taken[k], drop = true, true
					break
				}
			}
		}
		if !drop {
			keep = append(keep, i)
		}
	}

	// In order: by the lines both have, and between two of those by place, the save's first.
	var out []string
	add := func(x ownLine) {
		if n := len(out); n > 0 {
			out[n-1] = endLine(out[n-1])
		}
		out = append(out, x.text)
	}
	li := 0
	flush := func(to int) {
		for ; li < to; li++ {
			add(l[li])
		}
	}
	for i, x := range s {
		if same[i] >= 0 {
			flush(same[i])
			continue
		}
		if !slices.Contains(keep, i) {
			continue
		}
		end := len(l) // up to the next line both have
		for _, to := range same[i:] {
			if to >= 0 {
				end = to
				break
			}
		}
		for li < end && l[li].at < x.at || li < end && slices.Contains(same[:i], li) {
			flush(li + 1)
		}
		add(x)
	}
	flush(len(l))
	return out, true
}

// rewords reports whether later says all that l does, so l can go for it: it has all of l's words
// in order, or more than half of them when the two edits are known to have lines in common.
func rewords(l, later string, related bool) bool {
	a, b := wordsOf(l), wordsOf(later)
	if len(a) == 0 || !saysSomething(l) {
		return false
	}
	i, has := 0, 0
	for _, w := range b {
		if i < len(a) && a[i] == w {
			i++
		}
	}
	for _, w := range a {
		if slices.Contains(b, w) {
			has++
		}
	}
	return i == len(a) || related && 2*has > len(a)
}

// overlayJSON is the JSON object wrote with what folder changed in start, key by key. false: one of
// them is no object.
func overlayJSON(start, wrote, folder []byte) ([]byte, bool) {
	var b, w, f map[string]json.RawMessage
	_ = json.Unmarshal(start, &b) // none, or no object: every key is new
	if json.Unmarshal(wrote, &w) != nil || json.Unmarshal(folder, &f) != nil || w == nil || f == nil {
		return nil, false
	}
	for k := range b {
		if _, ok := f[k]; !ok {
			delete(w, k)
		}
	}
	for k, v := range f {
		if sameJSON(b[k], v) {
			continue
		}
		if both, ok := overlayJSON(b[k], w[k], v); ok {
			v = both
		}
		w[k] = v
	}
	raw, err := json.Marshal(w)
	return raw, err == nil
}

func endLine(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// mergeJSON merges the JSON objects saved and other, key by key, down to values that are not
// objects: those one side changed are taken, those both changed two ways are a conflict.
func mergeJSON(base, saved, other []byte) ([]byte, bool) {
	object := func(b []byte) (map[string]json.RawMessage, bool) {
		var m map[string]json.RawMessage
		return m, json.Unmarshal(b, &m) == nil && m != nil
	}
	s, ok1 := object(saved)
	o, ok2 := object(other)
	if !ok1 || !ok2 {
		return nil, false
	}
	b, _ := object(base) // none, or no object: every key is new in both
	out := map[string]json.RawMessage{}
	keys := map[string]bool{}
	for _, m := range []map[string]json.RawMessage{s, o} {
		for k := range m {
			keys[k] = true
		}
	}
	for k := range keys {
		bv, sv, ov := b[k], s[k], o[k]
		switch {
		case sameJSON(sv, ov), sameJSON(bv, ov):
			if sv != nil {
				out[k] = sv
			}
		case sameJSON(bv, sv):
			if ov != nil {
				out[k] = ov
			}
		case sv == nil || ov == nil:
			return nil, false
		default:
			v, ok := mergeJSON(bv, sv, ov)
			if !ok {
				return nil, false
			}
			out[k] = v
		}
	}
	raw, err := json.Marshal(out)
	return raw, err == nil
}

// sameJSON: a and b are the same value, or both missing (nil).
func sameJSON(a, b json.RawMessage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	var x, y bytes.Buffer
	return json.Compact(&x, a) == nil && json.Compact(&y, b) == nil && bytes.Equal(x.Bytes(), y.Bytes())
}

// lineRule is what mergeLines does where both sides changed the same lines of base.
type lineRule int

const (
	refuse   lineRule = iota // it is a conflict
	keepBoth                 // keep both, saved's first
	own                      // both are one turn's: ownLines
	ownNote                  // own, keeping both where it is not clear
)

// mergeLines is a three-way merge by line. Where both sides only added, it keeps both, saved's
// first, and what both added alike once; where both changed the same lines of base, rule says.
func mergeLines(base, saved, other string, rule lineRule) (string, bool) {
	b, s, o := splitLines(base), splitLines(saved), splitLines(other)
	sm, ok1 := matchLines(b, s)
	om, ok2 := matchLines(b, o)
	if !ok1 || !ok2 {
		if rule == keepBoth { // too different to align: every line is kept
			return saved + other, true
		}
		return "", false
	}
	var out strings.Builder
	write := func(lines []string) {
		for _, l := range lines {
			out.WriteString(l)
		}
	}
	bi, si, oi := 0, 0, 0
	for bi < len(b) || si < len(s) || oi < len(o) {
		if bi < len(b) && sm[bi] == si && om[bi] == oi { // the same line in all three
			out.WriteString(b[bi])
			bi, si, oi = bi+1, si+1, oi+1
			continue
		}
		// the changed run ends at the next line of base both sides still have
		be, se, oe := bi, len(s), len(o)
		for be < len(b) && (sm[be] < 0 || om[be] < 0) {
			be++
		}
		if be < len(b) {
			se, oe = sm[be], om[be]
		}
		was, now, theirs := b[bi:be], s[si:se], o[oi:oe]
		switch {
		case slices.Equal(now, theirs), slices.Equal(was, theirs):
			write(now)
		case slices.Equal(was, now):
			write(theirs)
		case rule == own, rule == ownNote:
			inRun := func(m []int, from int) []int {
				out := slices.Clone(m[bi:be])
				for i := range out {
					out[i] = max(out[i]-from, -1)
				}
				return out
			}
			lines, ok := ownLines(was, now, theirs, inRun(sm, si), inRun(om, oi), rule == ownNote)
			if !ok {
				return "", false
			}
			write(lines)
		case rule == keepBoth, len(was) == 0:
			write(bothLines(now, theirs))
		default:
			return "", false
		}
		bi, si, oi = be, se, oe
	}
	return out.String(), true
}

// bothLines is a's lines, then b's, each on its own (a's last may lack its newline); when one has all
// of the other's lines in order, it alone.
func bothLines(a, b []string) []string {
	within := func(a, b []string) bool {
		i := 0
		for _, l := range b {
			if i < len(a) && endLine(a[i]) == endLine(l) {
				i++
			}
		}
		return i == len(a)
	}
	switch {
	case within(a, b):
		return b
	case within(b, a):
		return a
	}
	out := slices.Clone(a)
	out[len(out)-1] = endLine(out[len(out)-1]) // a is not empty: it would be within b
	return append(out, b...)
}

func splitLines(s string) []string {
	if s == "" {
		return []string{}
	}
	l := strings.SplitAfter(s, "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return l
}

// matchLines is, for each line of a, the line of b it is still (-1: it was removed), from a
// shortest edit script (Myers); false when that is longer than maxMergeEdits.
func matchLines(a, b []string) ([]int, bool) {
	m := make([]int, len(a))
	for i := range m {
		m[i] = -1
	}
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		m[pre] = pre
		pre++
	}
	n, k := len(a), len(b)
	for n > pre && k > pre && a[n-1] == b[k-1] {
		n, k = n-1, k-1
		m[n] = k
	}
	x, y := a[pre:n], b[pre:k]
	v := map[int]int{1: 0}
	var trace []map[int]int
	for d := 0; ; d++ {
		if d > maxMergeEdits || d > len(x)+len(y) {
			return nil, false
		}
		cur := make(map[int]int, d+2)
		done := false
		for q := -d; q <= d; q += 2 {
			var i int
			if q == -d || q != d && v[q-1] < v[q+1] {
				i = v[q+1]
			} else {
				i = v[q-1] + 1
			}
			j := i - q
			for i < len(x) && j < len(y) && i >= 0 && j >= 0 && x[i] == y[j] {
				i, j = i+1, j+1
			}
			cur[q] = i
			if i >= len(x) && j >= len(y) {
				done = true
				break
			}
		}
		trace = append(trace, v)
		v = cur
		if done {
			break
		}
	}
	i, j := len(x), len(y)
	for d := len(trace) - 1; d >= 0; d-- {
		prev, q := trace[d], i-j
		pq := q - 1
		if q == -d || q != d && prev[q-1] < prev[q+1] {
			pq = q + 1
		}
		pi := prev[pq]
		pj := pi - pq
		for i > pi && j > pj && i > 0 && j > 0 {
			i, j = i-1, j-1
			m[pre+i] = pre + j
		}
		i, j = pi, pj
	}
	return m, true
}

// contentOf is the content of botID's file at p whose SHA-256 is sum, from its revisions ("" for
// no sum, a file that did not exist); false when no revision has it.
func contentOf(ctx context.Context, tx pgx.Tx, botID, p, sum string) (string, bool, error) {
	if sum == "" {
		return "", true, nil
	}
	var content string
	err := tx.QueryRow(ctx, `SELECT content FROM bot_file_revisions WHERE bot_id = $1 AND path = $2 AND sha256 = $3 AND op = 'write' ORDER BY revision DESC LIMIT 1`,
		botID, p, sum).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return content, err == nil, err
}

// lockBot takes botID's row lock, which every writer of its files and every start of its turns
// holds; a deleted bot's too.
func lockBot(ctx context.Context, tx pgx.Tx, botID string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id = $1 FOR NO KEY UPDATE`, botID)
	return err
}

// savedFile is botID's file at p now, locked; ok false when there is none.
func savedFile(ctx context.Context, tx pgx.Tx, botID, p string) (content, sum string, ok bool, err error) {
	err = tx.QueryRow(ctx, `SELECT content, sha256 FROM bot_files WHERE bot_id = $1 AND path = $2 FOR UPDATE`, botID, p).Scan(&content, &sum)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return content, sum, err == nil, err
}

// syncTurnEdit saves folder, the copy of the file at p in turn t's folder when it ended. start is the
// SHA-256 it started with, and wrote what the turn itself last saved there with intelligence bot
// file (t's written_files): its edit builds on that, and is merged with what others saved since.
func (e *Engine) syncTurnEdit(ctx context.Context, tx pgx.Tx, t Turn, p, folder, start string, wrote map[string]string, now time.Time) (bool, error) {
	sum, own := wrote[p]
	if !own || sum == "" { // not saved, or deleted: the copy stands for itself
		if own {
			start = ""
		}
		return e.syncEdit(ctx, tx, t, p, folder, start, now)
	}
	was, ok1, err := contentOf(ctx, tx, t.BotID, p, start)
	if err != nil {
		return false, err
	}
	saved, ok2, err := contentOf(ctx, tx, t.BotID, p, sum)
	if err != nil {
		return false, err
	}
	if ok1 && ok2 {
		if v, ok := ownEdit(p, was, saved, folder); ok && checkContent(v) == nil {
			return e.syncEdit(ctx, tx, t, p, v, sum, now)
		}
	}
	return e.syncEdit(ctx, tx, t, p, folder, start, now)
}

// brokenJSON: the file at p is JSON by its name, and content is not.
func brokenJSON(p, content string) bool {
	return strings.HasSuffix(p, ".json") && !json.Valid([]byte(content))
}

// syncEdit saves content, turn t's version of the file at p, which was baseSum ("": not there)
// when t last knew it: as it is when nobody saved the file since, else merged; a conflict is stored
// beside it. Broken JSON never takes the place of valid, and always gives way to it: a gate may read
// the file at any time. It reports whether any bot file changed.
func (e *Engine) syncEdit(ctx context.Context, tx pgx.Tx, t Turn, p, content, baseSum string, now time.Time) (bool, error) {
	saved, sum, exists, err := savedFile(ctx, tx, t.BotID, p)
	if err != nil {
		return false, err
	}
	kind := conflictBothEdited
	switch {
	case exists && saved == content:
		return false, nil
	case exists && brokenJSON(p, content) && !brokenJSON(p, saved):
		kind = conflictBrokenJSON
	case exists && sum != baseSum && brokenJSON(p, saved) && !brokenJSON(p, content):
		if err := e.keepAside(ctx, tx, t, p, saved, conflictBrokenJSON, now); err != nil {
			return false, err
		}
		_, err := writeFile(ctx, tx, t.Account, t.BotID, turnActor(t), p, content, "", now)
		return err == nil, err
	case !exists && baseSum == "", exists && sum == baseSum:
		_, err := writeFile(ctx, tx, t.Account, t.BotID, turnActor(t), p, content, "", now)
		return err == nil, err
	case !exists:
		kind = conflictEditedAfterDelete
	default:
		base, known, err := contentOf(ctx, tx, t.BotID, p, baseSum)
		if err != nil {
			return false, err
		}
		if merged, ok := mergeFile(p, base, saved, content); known && ok && checkContent(merged) == nil {
			if merged == saved {
				return false, nil
			}
			_, err := writeFile(ctx, tx, t.Account, t.BotID, turnActor(t), p, merged, "", now)
			return err == nil, err
		}
	}
	return true, e.keepAside(ctx, tx, t, p, content, kind, now)
}

// keepAside stores content, the version of the file at p that gave way when turn t ended, under
// conflicts/, and records it.
func (e *Engine) keepAside(ctx context.Context, tx pgx.Tx, t Turn, p, content, kind string, now time.Time) error {
	at := conflictPath(t.ID, p)
	if _, err := writeFile(ctx, tx, t.Account, t.BotID, turnActor(t), at, content, "", now); err != nil {
		return err
	}
	e.logf("bot %s turn %s: the turn's %s was not merged with the saved one (%s); the version that gave way is at %s", t.BotID, t.ID, p, kind, at)
	return recordConflict(ctx, tx, t, p, at, kind, now)
}

// syncDelete deletes the file at p, which turn t deleted, unless someone else saved it since t last
// knew it: then it stays, as a conflict.
func (e *Engine) syncDelete(ctx context.Context, tx pgx.Tx, t Turn, p, baseSum string, now time.Time) (bool, error) {
	_, sum, exists, err := savedFile(ctx, tx, t.BotID, p)
	if err != nil || !exists {
		return false, err
	}
	if sum != baseSum {
		e.logf("bot %s turn %s: %s was edited elsewhere while the turn deleted it; kept", t.BotID, t.ID, p)
		return true, recordConflict(ctx, tx, t, p, "", conflictDeletedAfterEdit, now)
	}
	return true, deleteFile(ctx, tx, t.Account, t.BotID, turnActor(t), p, now)
}

// conflictPath is where turn's version of the file at p is kept: conflicts/<turn>-<p, flat>.
func conflictPath(turn, p string) string {
	flat := strings.ReplaceAll(p, "/", "-")
	if len(flat) > maxConflictFilePathSegment { // keep its end, the name and its extension
		flat = strings.TrimSpace(strings.ToValidUTF8(flat[len(flat)-maxConflictFilePathSegment:], ""))
	}
	return path.Join(conflictsDir, turn[:8]+"-"+flat)
}

func recordConflict(ctx context.Context, tx pgx.Tx, t Turn, p, stored, kind string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO bot_file_conflicts (account_id, bot_id, turn_id, path, stored_path, kind, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, t.Account, t.BotID, t.ID, p, stored, kind, now)
	return err
}

// Conflict is an edit of an earlier turn that was not merged, as the next turn's prompt tells it.
type Conflict struct {
	Path, StoredPath, Kind string
}

// tellConflicts is botID's conflicts no turn was told of yet (or only one that has not started, or failed), now
// told to turn.
func tellConflicts(ctx context.Context, tx pgx.Tx, botID, turn string) ([]Conflict, error) {
	rows, err := tx.Query(ctx, `UPDATE bot_file_conflicts SET told_turn_id = $2 WHERE id IN (
			SELECT c.id FROM bot_file_conflicts c LEFT JOIN bot_turns told ON told.id = c.told_turn_id
			WHERE c.bot_id = $1 AND (told.id IS NULL OR told.status IN ('queued', 'failed', 'canceled'))
			ORDER BY c.id LIMIT $3)
		RETURNING path, stored_path, kind`, botID, turn, maxConflictsTold)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Conflict, error) {
		var c Conflict
		return c, r.Scan(&c.Path, &c.StoredPath, &c.Kind)
	})
}

// turnBase is the SHA-256 of the file at p as turn t last knew it ("" when there was none): what it
// last wrote there itself, else what it started with. ok is false for a turn the engine did not
// start, which got no files. It locks the bot, so nothing is saved between this and t's write.
func turnBase(ctx context.Context, tx pgx.Tx, t Turn, p string) (sum string, ok bool, err error) {
	if err := lockBot(ctx, tx, t.BotID); err != nil {
		return "", false, err
	}
	err = tx.QueryRow(ctx, `SELECT coalesce(written_files->>$2, base_files->>$2, ''), start_command_id IS NOT NULL FROM bot_turns WHERE id = $1`, t.ID, p).Scan(&sum, &ok)
	return sum, ok, err
}

// noteWritten records that turn t knows the file at p as sum ("" deleted).
func noteWritten(ctx context.Context, tx pgx.Tx, t Turn, p, sum string) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET written_files = written_files || jsonb_build_object($2::text, $3::text) WHERE id = $1`, t.ID, p, sum)
	return err
}

// turnWrite is `intelligence bot file write`: turn t's content for the file at p. With expect it is
// writeFile's; without, it is merged with what others saved there since t last knew the file. A
// true conflict is refused: the turn still has its content, and can read the file and write again.
// So is broken JSON over valid; valid JSON over broken is always taken.
func turnWrite(ctx context.Context, tx pgx.Tx, t Turn, p, content, expect string, now time.Time) (File, error) {
	baseSum, ok, err := turnBase(ctx, tx, t, p)
	if err != nil {
		return File{}, err
	}
	saved, sum, exists, err := savedFile(ctx, tx, t.BotID, p)
	if err != nil {
		return File{}, err
	}
	if exists && brokenJSON(p, content) && !brokenJSON(p, saved) {
		return File{}, bad("this is not valid JSON, and %s is: it was not changed. Write it again as valid JSON", p)
	}
	actor, merged := turnActor(t), content
	if expect == "" && ok {
		switch {
		case sum == baseSum: // nobody saved it since, or there is none and was none
		case exists && brokenJSON(p, saved) && !brokenJSON(p, content):
		case !exists:
			return File{}, conflict("%s was deleted since this turn started: write it with --expect new to bring it back", p)
		default:
			base, known, err := contentOf(ctx, tx, t.BotID, p, baseSum)
			if err != nil {
				return File{}, err
			}
			merged, ok = mergeFile(p, base, saved, content)
			if known && ok && len(merged) > MaxFileBytes {
				return File{}, &Error{Status: 413, Msg: fmt.Sprintf("%s was changed since this turn last read it, and with both changes it is %s: a bot file may be at most 256 KiB, "+
					"so nothing was saved. Read it again (intelligence bot file read), then write a shorter one with --expect %s", p, hostclient.KiB(int64(len(merged))), sum)}
			}
			if !known || !ok || checkContent(merged) != nil {
				return File{}, conflict("%s was changed since this turn last read it, in the same place: read it again (intelligence bot file read), "+
					"then write it with --expect %s", p, sum)
			}
		}
	}
	f, err := writeFile(ctx, tx, t.Account, t.BotID, actor, p, content, expect, now)
	if err != nil {
		return File{}, err
	}
	if merged != content { // its own version is a revision too: the base of its next write
		if f, err = writeFile(ctx, tx, t.Account, t.BotID, actor, p, merged, "", now); err != nil {
			return File{}, err
		}
	}
	return f, noteWritten(ctx, tx, t, p, SHA256(content))
}

// turnDelete is `intelligence bot file rm`: refused when others changed the file since t last knew it.
func turnDelete(ctx context.Context, tx pgx.Tx, t Turn, p string, now time.Time) error {
	baseSum, ok, err := turnBase(ctx, tx, t, p)
	if err != nil {
		return err
	}
	_, sum, exists, err := savedFile(ctx, tx, t.BotID, p)
	if err != nil {
		return err
	}
	if ok && exists && sum != baseSum {
		return conflict("%s was changed since this turn last read it: read it again (intelligence bot file read), and to delete it all the same, "+
			"write it with --expect %s first", p, sum)
	}
	if err := deleteFile(ctx, tx, t.Account, t.BotID, turnActor(t), p, now); err != nil {
		return err
	}
	return noteWritten(ctx, tx, t, p, "")
}
