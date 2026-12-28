package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/signoff"
)

// What a sign-off shows of the environment file, and what a land needs of it (README, Repository
// environments, A commit that changes the file).
//
// Every later run starts with this file, so a person who signs a change of it sees all of that change,
// and only the version they saw lands. It is read from the run's commits, which are what lands, and never
// from its index or working tree. The two versions are compared here, as text: no Git attribute,
// driver or configuration of the repository's has a say. The land compares the version it is about to
// push, and the one it replaces, with those the sign-off showed.

// A checkpoint is the run's backup, and the change it read goes with its result in one message to the server
// (hostclient.MaxFrame). So what is shown of the file is bounded, as text and as JSON, and one that would be
// larger is left out and said to be. Both take a file of the largest size put in the place of another,
// unless it is made of characters that grow when they are shown.
const (
	maxEnvironmentDiff = 384 << 10
	maxEnvironmentJSON = 1 << 20
	maxSetupScripts    = 50 // the names of changed setup scripts
)

// notShownInFull starts what stands in the place of a diff too large to send.
const notShownInFull = "NOT SHOWN IN FULL: "

// noEnvironmentFile stands for a commit without the file where a version is named.
const noEnvironmentFile = "-"

const (
	// LandSignoffEnv carries to `runner land`, from the host, which change of the environment file the
	// run's sign-off showed in full (environmentStep), signoffNotNeeded or signoffShowedNone. Without
	// it a land changes no environment file.
	LandSignoffEnv = "INTELLIGENCE_LAND_SIGNOFF"

	signoffNotNeeded  = "not-needed" // no person signs this run's change
	signoffShowedNone = "none"

	// BackToTheSignoff is what a land says of an environment file the sign-off did not show.
	BackToTheSignoff = "go back to the sign-off"
)

// environmentVersion is the environment file as a commit has it.
type environmentVersion struct {
	mode, object string // of its entry; "" when the commit has no file there
	source       string
	readable     bool // a regular file within the size limit: source is all of it
}

func environmentAt(ctx context.Context, env []string, repo, commit string) (environmentVersion, error) {
	var v environmentVersion
	env = asPushed(env)
	entry, err := git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", EnvironmentFile)
	if err != nil || entry == "" {
		return v, err
	}
	meta := strings.Fields(entry)
	if len(meta) < 3 || !shaRE.MatchString(meta[2]) {
		return v, errors.New("git ls-tree answered with no entry")
	}
	v.mode, v.object = meta[0], meta[2]
	if meta[1] != "blob" || !strings.HasPrefix(v.mode, "100") {
		return v, nil
	}
	size, err := git(ctx, env, repo, "cat-file", "-s", v.object)
	if err != nil {
		return v, err
	}
	if n, err := strconv.ParseInt(size, 10, 64); err != nil || n > maxEnvironmentFile {
		return v, err
	}
	src, err := gitBytes(ctx, env, repo, "cat-file", "blob", v.object)
	if err != nil {
		return v, err
	}
	v.source, v.readable = string(src), true
	return v, nil
}

// id names the version: the file's fingerprint, or what else is there.
func (v environmentVersion) id() string {
	switch {
	case v.object == "":
		return noEnvironmentFile
	case v.readable:
		return EnvironmentFingerprint(v.source)
	}
	return "object-" + v.object
}

func (v environmentVersion) same(w environmentVersion) bool {
	return v.mode == w.mode && v.object == w.object
}

// environmentStep names a change of the file from one version to another.
func environmentStep(from, to string) string { return from + ".." + to }

// readEnvironmentChange is what the commits from base to head do to the environment file, for a person to
// sign. It never fails: what cannot be read is said to be unread, and why, and whether the commits
// themselves are what is wrong.
func readEnvironmentChange(ctx context.Context, env []string, repo, base, head string) *signoff.EnvironmentChange {
	unread := func(why string) *signoff.EnvironmentChange {
		return &signoff.EnvironmentChange{State: signoff.EnvironmentUnread, Reason: why}
	}
	wrong := func(format string, args ...any) *signoff.EnvironmentChange {
		return &signoff.EnvironmentChange{State: signoff.EnvironmentUnread, Reason: fmt.Sprintf(format, args...), Fix: true}
	}
	was, err := environmentAt(ctx, env, repo, base)
	if err != nil {
		return unread("reading it before the change: " + redactOutput(err.Error()))
	}
	is, err := environmentAt(ctx, env, repo, head)
	if err != nil {
		return unread("reading it at " + short(head) + ": " + redactOutput(err.Error()))
	}
	switch {
	case was.same(is):
	case is.object != "" && !is.readable:
		return wrong("at %s it is not a regular file of at most %d KiB: commit it as one, or remove it", short(head), maxEnvironmentFile>>10)
	case credentialLine(is.source) != 0:
		return wrong("line %d of it at %s looks like a credential or a private key: take it out, for the file never holds one", credentialLine(is.source), short(head))
	}
	scripts, err := changedSetupScripts(ctx, env, repo, base, head, is)
	if err != nil {
		return unread("reading whether its setup's scripts change: " + redactOutput(err.Error()))
	}
	c := &signoff.EnvironmentChange{State: signoff.EnvironmentUnchanged, From: was.id(), To: is.id(), Scripts: scripts}
	if !was.same(is) {
		c.State = signoff.EnvironmentChanged
		c.Diff, c.Full = environmentDiff(was, is, maxEnvironmentDiff)
	}
	return c
}

// fitEnvironment bounds what a container says of the file's change, whatever runner it has, before the host
// sends it on: a change that is too large is not worth the checkpoint it came with.
func fitEnvironment(c *signoff.EnvironmentChange) *signoff.EnvironmentChange {
	if c == nil || jsonSize(c) <= maxEnvironmentJSON+maxEnvironmentJSON/4 {
		return c
	}
	if c.State != signoff.EnvironmentChanged || jsonSize(c.Diff) <= maxEnvironmentJSON {
		return &signoff.EnvironmentChange{State: signoff.EnvironmentUnread, Reason: "the run's container said more of it than Intelligence takes"}
	}
	return &signoff.EnvironmentChange{State: signoff.EnvironmentChanged, Diff: tooLargeToShow()}
}

// jsonSize is how long v is as JSON.
func jsonSize(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return math.MaxInt
	}
	return len(b)
}

func tooLargeToShow() string {
	return notShownInFull + "the change of " + EnvironmentFile + " is too large to show, so it cannot land from this sign-off. Read it in the commit.\n"
}

// changedSetupScripts are the files that the setup of the file is runs and the commits from base to head
// change: .agents/setup when it is the setup, else what the setup's commands name.
func changedSetupScripts(ctx context.Context, env []string, repo, base, head string, is environmentVersion) ([]string, error) {
	if !is.readable {
		return nil, nil
	}
	e, err := ParseEnvironment([]byte(is.source))
	if err != nil {
		return nil, nil // no run can use it, and its try says why
	}
	named := []string{AgentsSetup}
	if e.Setup != nil {
		named = nil
		for _, command := range e.Setup.Run {
			for _, w := range strings.FieldsFunc(command, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("\"'`;&|()<>=", r) }) {
				named = append(named, path.Clean(w))
			}
		}
	}
	out, err := gitBytes(ctx, asPushed(env), repo, "diff-tree", "-r", "-z", "--name-only", "--no-renames", base, head)
	if err != nil {
		return nil, err
	}
	var scripts []string
	for name := range strings.SplitSeq(string(out), "\x00") {
		if name != "" && slices.Contains(named, name) {
			if len(scripts) == maxSetupScripts {
				return append(scripts, "and more"), nil
			}
			scripts = append(scripts, visibleText(name))
		}
	}
	return scripts, nil
}

// unshownEnvironment is why landed, on base, may not land for its environment file: it changes the file,
// and the sign-off did not show that very change in full (shown). tried is untriedEnvironment's.
func unshownEnvironment(ctx context.Context, env []string, repo, base, landed, tried, shown string) (string, error) {
	if tried == landAnyEnvironment || shown == signoffNotNeeded {
		return "", nil
	}
	was, err := environmentAt(ctx, env, repo, base)
	if err != nil {
		return "", err
	}
	is, err := environmentAt(ctx, env, repo, landed)
	if err != nil || was.same(is) || shown == environmentStep(was.id(), is.id()) {
		return "", err
	}
	return fmt.Sprintf("%s: %s would change %s on %s, and the run's sign-off did not show that change of it in full. Nothing was pushed. "+
		"Send the run back to its sign-off step, so that a person sees it as it would land: intelligence workflow back",
		BackToTheSignoff, short(landed), EnvironmentFile, short(base)), nil
}

// environmentDiff is a unified diff of was and is. full is whether it shows all of the file as it will be: one
// of over most bytes, or too long as JSON, is left out, and a line says so in its place. Lines the change
// adds are shown as they are, for a file with a credential is refused before; in a line it removes, what
// looks like one is taken out. An old version that is no readable file is named as that: nothing of it is
// left in the new one, all of which is shown.
func environmentDiff(was, is environmentVersion, most int) (diff string, full bool) {
	var b strings.Builder
	name := func(v environmentVersion, side string) string {
		if v.object == "" {
			return "/dev/null"
		}
		return side + "/" + EnvironmentFile
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", name(was, "a"), name(is, "b"))
	if was.object != "" && is.object != "" && was.mode != is.mode {
		fmt.Fprintf(&b, "old mode %s\nnew mode %s\n", was.mode, is.mode)
	}
	if was.object != "" && !was.readable {
		fmt.Fprintf(&b, "The version before this change cannot be shown: it is not a regular file of at most %d KiB.\n", maxEnvironmentFile>>10)
	}
	for _, h := range diffHunks(diffLines(fileLines(was.source), fileLines(is.source))) {
		if b.Len()+len(h) > most {
			return tooLargeToShow(), false
		}
		b.WriteString(h)
	}
	if jsonSize(b.String()) > maxEnvironmentJSON {
		return tooLargeToShow(), false
	}
	return b.String(), true
}

// fileLines are the lines of source, each with its line break.
func fileLines(source string) []string {
	lines := strings.SplitAfter(source, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// diffLine is a line of a diff: kind is ' ', '-' or '+'.
type diffLine struct {
	kind byte
	text string
}

// maxDiffCells bounds the table diffLines compares two files with. Past it all of the lines between the
// first and the last difference are shown as replaced, which is as true and only longer.
const maxDiffCells = 4 << 20

func diffLines(a, b []string) []diffLine {
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	end := 0
	for end < len(a)-start && end < len(b)-start && a[len(a)-1-end] == b[len(b)-1-end] {
		end++
	}
	out := make([]diffLine, 0, len(a)+len(b))
	add := func(kind byte, lines []string) {
		for _, l := range lines {
			out = append(out, diffLine{kind, l})
		}
	}
	add(' ', a[:start])
	x, y := a[start:len(a)-end], b[start:len(b)-end]
	if (len(x)+1)*(len(y)+1) > maxDiffCells {
		add('-', x)
		add('+', y)
	} else {
		// common[i*w+j] is the most lines that x[i:] and y[j:] have in common, in order.
		w := len(y) + 1
		common := make([]int32, (len(x)+1)*w)
		for i := len(x) - 1; i >= 0; i-- {
			for j := len(y) - 1; j >= 0; j-- {
				if x[i] == y[j] {
					common[i*w+j] = common[(i+1)*w+j+1] + 1
				} else {
					common[i*w+j] = max(common[(i+1)*w+j], common[i*w+j+1])
				}
			}
		}
		i, j := 0, 0
		for i < len(x) && j < len(y) {
			switch {
			case x[i] == y[j]:
				add(' ', x[i:i+1])
				i, j = i+1, j+1
			case common[(i+1)*w+j] >= common[i*w+j+1]:
				add('-', x[i:i+1])
				i++
			default:
				add('+', y[j:j+1])
				j++
			}
		}
		add('-', x[i:])
		add('+', y[j:])
	}
	add(' ', a[len(a)-end:])
	return out
}

// diffContext is how many unchanged lines stand beside a change.
const diffContext = 3

// diffHunks are the parts of a unified diff, each with its header.
func diffHunks(lines []diffLine) []string {
	keep := make([]bool, len(lines))
	for i, l := range lines {
		if l.kind != ' ' {
			for k := max(i-diffContext, 0); k <= min(i+diffContext, len(lines)-1); k++ {
				keep[k] = true
			}
		}
	}
	var out []string
	was, is := 0, 0 // the lines of each file before lines[i]
	for i := 0; i < len(lines); {
		if !keep[i] {
			was, is, i = was+1, is+1, i+1 // only an unchanged line is left out
			continue
		}
		var body strings.Builder
		fromWas, fromIs := was, is
		for ; i < len(lines) && keep[i]; i++ {
			l := lines[i]
			text, ended := strings.CutSuffix(l.text, "\n")
			if l.kind == '-' {
				text = redactOutput(text) // of this line alone: nothing beside it goes too
			}
			body.WriteByte(l.kind)
			body.WriteString(visibleText(text) + "\n")
			if !ended {
				body.WriteString("\\ No newline at end of file\n")
			}
			if l.kind != '+' {
				was++
			}
			if l.kind != '-' {
				is++
			}
		}
		out = append(out, fmt.Sprintf("@@ -%s +%s @@\n", hunkRange(fromWas, was), hunkRange(fromIs, is))+body.String())
	}
	return out
}

// hunkRange is the lines after from up to to, as a hunk's header has them.
func hunkRange(from, to int) string {
	if from == to {
		return fmt.Sprintf("%d,0", from)
	}
	return fmt.Sprintf("%d,%d", from+1, to-from)
}

// visibleText is s with each character that shows nothing, or changes how those beside it show, named
// in its place: <U+202E>, and <0xFF> for a byte that is no text.
func visibleText(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, "<0x%02X>", s[0])
		case r != '\t' && hiddenRune(r):
			fmt.Fprintf(&b, "<U+%04X>", r)
		default:
			b.WriteString(s[:n])
		}
		s = s[n:]
	}
	return b.String()
}

// blankRunes are letters and marks that show as nothing, though Unicode has them as graphic characters.
var blankRunes = []rune{0x034F, 0x115F, 0x1160, 0x17B4, 0x17B5, 0x2800, 0x3164, 0xFFA0}

func hiddenRune(r rune) bool {
	switch {
	case r == ' ':
		return false
	case !unicode.IsGraphic(r): // controls, formats, separators, private and unassigned code points
		return true
	}
	return unicode.In(r, unicode.Zs, unicode.Variation_Selector) || slices.Contains(blankRunes, r)
}
