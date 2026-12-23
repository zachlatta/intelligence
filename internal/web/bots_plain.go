package web

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/bot"
)

// What a bot's chat says of its machinery, in words for a reader: never a command, a prompt, raw
// JSON or an id. The transcript has those.

const botWordsRunes = 160

var (
	// an id, with the quotes or brackets around it, and what names it before
	botIDsRe  = regexp.MustCompile("(?i)(\\b(?:runs?|commits?|sessions?|agents?|tasks?|messages?|turns?|builds?|goals?|routines?|proposals?|tokens?|ids?)\\s+)?([(\\[]?`*)((?:[0-9a-z_./]+-)*[0-9a-z_./]+)(`*[)\\]]?)")
	botUUIDRe = regexp.MustCompile("(?i)^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$")
	botHexRe  = regexp.MustCompile("(?i)^[0-9a-f]{7,}$")
	// an id that says what it is of: "wks_1a2b3c4d5e6f", "agent-1a2b3c4d" (a machine's name is neither)
	botTypedRe = regexp.MustCompile(`(?i)^(?:[a-z]+_)+([0-9a-z]{8,})$`)
	botOfRe    = regexp.MustCompile(`(?i)^(?:run|commit|session|agent|task|message|turn|build|goal|routine|proposal|token|thread|workspace|request)-(.+)$`)
	botSpanRe  = regexp.MustCompile("`[^`]*`")
	botCodeRe  = regexp.MustCompile(`[\s$|<>{]`)
	botJSONRe  = regexp.MustCompile(`[{\[]\s*"|"\s*:\s*["{\[0-9]`)
	botFromRe  = regexp.MustCompile(`^From [^.:\n]{1,200}(?:\([^)]*\))?[.:]\s*`)
	botNotesRe = regexp.MustCompile(`(^|[/\s'"=])((MEMORY|USER|SOUL|AGENTS|NOTES)\.md|memory/|pages/|notes/)`)
	botSkillRe = regexp.MustCompile(`(^|[/\s'"=])SKILL\.md`)
	// a line that begins with a name: "Ann, ...", "**Ann:** ...", "@ann ...", "For Ann: ..."; a question after one; or what is "for Ann" or "needs Ann"
	botAddressRe = regexp.MustCompile(`(?m)^[\s>*_#-]*(?:\d+[.)]\s*)?[*_]*(?:(?i:for\s+)?([A-Z][a-z]{2,})[*_]*[,:]|@([A-Za-z]{3,})\b)|\b([A-Z][a-z]{2,}),[^.?\n]*\?|\b(?:[Ff]or|[Nn]eeds?)\s+([A-Z][a-z]{2,})\b`)
	// what asks its reader for something, or links to what only the owner can approve
	botAsksRe = regexp.MustCompile(`(?i)\bneeds? your\b|\bfor your (?:approval|ok)\b|\bwaiting (?:for|on) you\b|/agent-tokens#token-`)
	// a negative or no-action phrase immediately before "for <name>", "needs <name>", or an ask
	botNegBeforeRe = regexp.MustCompile(`(?i)(?:^|[\s([—–-])(?:(?:nothing|none|zero)(?:\s+(?:more|new|else|left|further|pending|urgent))?|no\s+(?:(?:new|further)\s+)?(?:action|need|input|work|reply|response|change|changes|item|items|thing|things|approval|decision)|not|never|without|no\s+longer|(?:does|do|did|will|would|should|can)\s+not|(?:doesn|don|didn|won|wouldn|shouldn|can)['’]t)(?:\s+(?:needed|required|left|else|here|there|to\s+\w+))?\s*$`)
	// harmless tail allowed after a negated "for <name>" / "needs <name>" or negated ask in the same sentence
	botNoActionTailRe = regexp.MustCompile(`(?i)^(?:\s+(?:to\s+(?:do|approve|sign|review|handle|step\s+in|worry\s+about)|approval|ok|input|action|reply|response|review|help|attention|decision|here|there|today|right\s+now|anymore|any\s+more|at\s+all|yet|now))*\s*$`)
	// a direct address whose entire sentence is purely a no-action statement (no comma-joined ask, no exception)
	botNoActionAfterRe = regexp.MustCompile(`(?i)^\s*(?:nothing(?:\s+(?:more|new|else|left|further))?(?:\s+(?:needed|required))?(?:\s+(?:for|from)\s+you)?(?:\s+to\s+do)?(?:\s+(?:here|there|today|right\s+now|anymore|any\s+more|at\s+all|yet|now))*|no\s+(?:(?:new|further)\s+)?(?:action|need|input|work)(?:\s+(?:needed|required))?(?:\s+(?:for|from)\s+you)?(?:\s+(?:here|there|today|right\s+now|anymore|any\s+more|at\s+all|yet|now))*|you\s+(?:do\s+not|don['’]t)\s+need\s+to\s+[^,;.!?\n]+)\s*$`)
	// a later sentence after a no-action opening that still asks or directs the owner
	botFollowUpAskRe = regexp.MustCompile(`(?i)\?|\b(?:you|your|please|must|should|needs?\s+to|has\s+to|let\s+me\s+know)\b`)
	botURLRe         = regexp.MustCompile(`https?://\S+`)
)

// botReadableLines are the lines of Markdown s with words to read, code blocks left out, as plain text.
func botReadableLines(s string) []string {
	var out []string
	fenced := false
	for line := range strings.Lines(s) {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || t == "" || strings.HasPrefix(t, "---") || strings.HasPrefix(t, "![") {
			continue
		}
		if p := botPreviewText(t); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// botIsID reports whether a word is an id: a UUID, a commit or the start of either, a long number, or
// one with what it is of before it.
func botIsID(w string) bool {
	if m := botOfRe.FindStringSubmatch(w); m != nil {
		w = m[1]
	}
	if m := botTypedRe.FindStringSubmatch(w); m != nil {
		return strings.ContainsAny(m[1], "0123456789")
	}
	return botUUIDRe.MatchString(w) || botHexRe.MatchString(w) && (len(w) >= 8 || strings.ContainsAny(w, "abcdefABCDEF")) && strings.ContainsAny(w, "0123456789")
}

// botWithoutIDs is the line s with no id in it: "commit 1a2b3c4d" is "commit", and an id that stands
// for a thing of its own is an ellipsis.
func botWithoutIDs(s string) string {
	s = botURLRe.ReplaceAllString(s, "a link")
	s = botIDsRe.ReplaceAllStringFunc(s, func(all string) string {
		m := botIDsRe.FindStringSubmatch(all)
		word := strings.TrimRight(m[3], ".")
		switch {
		case !botIsID(word):
			return all
		case m[1] != "" || strings.ContainsAny(m[2], "(["):
			return strings.TrimSpace(m[1]) + m[3][len(word):]
		}
		return "…" + m[3][len(word):]
	})
	return strings.NewReplacer(" ,", ",", " .", ".").Replace(strings.Join(strings.Fields(s), " "))
}

func botClip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimRight(string([]rune(s)[:n-1]), " ") + "…"
}

// botWords is what an agent wrote on its way as one plain line for a reader: its first line. It is
// empty when that is machinery (a command, JSON, an error, a prompt, a word for the engine).
func botWords(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasPrefix(text, bot.HeartbeatOK) || strings.HasPrefix(text, bot.NoReply) || strings.HasPrefix(text, "--- ") {
		return ""
	}
	if _, bad := bot.DetectProviderError("", text); bad {
		return ""
	}
	for line := range strings.Lines(text) {
		plain := botReadableLines(line)
		if len(plain) == 0 {
			if strings.HasPrefix(strings.TrimSpace(line), "```") {
				return ""
			}
			continue
		}
		if slices.ContainsFunc(botSpanRe.FindAllString(line, -1), botCodeRe.MatchString) || botJSONRe.MatchString(line) {
			return ""
		}
		words := strings.TrimSuffix(botWithoutIDs(plain[0]), ":")
		if words == "a link" || words == "…" {
			return ""
		}
		return botClip(words, botWordsRunes)
	}
	return ""
}

// botAbout is what a message of another bot or an agent is about, as its folded exchange says: its
// first line with words, after who it is from.
func botAbout(body string) string {
	for _, l := range botReadableLines(body) {
		if l = botWithoutIDs(botFromRe.ReplaceAllString(l, "")); l != "" {
			return botClip(l, botWordsRunes)
		}
	}
	return ""
}

// botOwnerName is what the app's own words, and so its bots, call the owner.
const botOwnerName = "Zach"

// botNegatedBefore reports whether the clause immediately before byte offset pos in body is a
// negative or no-action lead-in ("nothing for ...", "does not need ...", "no action needed for ...").
func botNegatedBefore(body string, pos int) bool {
	if pos <= 0 {
		return false
	}
	prefix := body[:pos]
	if i := strings.LastIndexAny(prefix, "\n.!?;:"); i >= 0 {
		prefix = prefix[i+1:]
	}
	return botNegBeforeRe.MatchString(prefix)
}

// botSentenceSplit returns the remainder of the sentence starting at byte offset pos in body
// (up to the next sentence-ending punctuation or newline) and everything after that sentence.
func botSentenceSplit(body string, pos int) (rest, after string) {
	if pos >= len(body) {
		return "", ""
	}
	s := body[pos:]
	if i := strings.IndexAny(s, "\n.!?"); i >= 0 {
		// Include '?' in rest so a question in the same sentence is never treated as pure no-action.
		if s[i] == '?' {
			return s[:i+1], s[i+1:]
		}
		return s[:i], s[i+1:]
	}
	return s, ""
}

// botHasFollowUpAsk reports whether text after a no-action sentence still asks or directs the owner.
func botHasFollowUpAsk(after string) bool {
	return strings.TrimSpace(after) != "" && botFollowUpAskRe.MatchString(after)
}

// botSpeaksTo reports whether body speaks to one of names (each what someone goes by, or a username
// that starts with it): a line begins with it, a question names it, or something is for them or asked
// of the reader. Pure negative/no-action mentions ("Nothing for Ann to do", "Nothing new for Ann",
// "Ann, nothing for you to do") fold ONLY when nothing else in the same sentence or a later sentence
// asks or directs the owner.
func botSpeaksTo(body string, names ...string) bool {
	for _, loc := range botAsksRe.FindAllStringIndex(body, -1) {
		rest, after := botSentenceSplit(body, loc[1])
		if !botNegatedBefore(body, loc[0]) || !botNoActionTailRe.MatchString(rest) || botHasFollowUpAsk(after) {
			return true
		}
	}
	for _, idx := range botAddressRe.FindAllStringSubmatchIndex(body, -1) {
		rest, after := botSentenceSplit(body, idx[1])
		followUp := botHasFollowUpAsk(after)
		// Group 4 is `\b(?:[Ff]or|[Nn]eeds?)\s+([A-Z][a-z]{2,})\b`.
		if idx[8] >= 0 && botNegatedBefore(body, idx[0]) && botNoActionTailRe.MatchString(rest) && !followUp {
			continue
		}
		// Groups 1 and 2 are line-start direct addresses ("Ann, ...", "@ann ...").
		if (idx[2] >= 0 || idx[4] >= 0) && botNoActionAfterRe.MatchString(rest) && !followUp {
			continue
		}
		var name string
		for g := 2; g <= 8; g += 2 {
			if idx[g] >= 0 {
				name = strings.ToLower(body[idx[g]:idx[g+1]])
				break
			}
		}
		if name != "" && slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(strings.ToLower(n), name) }) {
			return true
		}
	}
	return false
}

// botStepName says what a tool call does.
func botStepName(t toolView, name string) string {
	switch t.Type {
	case "read":
		return "Reading " + botFileKind(t.Path)
	case "write", "edit":
		switch kind := botFileKind(t.Path); {
		case kind == "its notes":
			return "Updating its notes"
		case t.Type == "edit":
			return "Changing " + kind
		default:
			return "Writing " + kind
		}
	case "search":
		if strings.Contains(strings.ToLower(name), "web") {
			return "Searching the web"
		}
		return "Looking through files"
	case "fetch":
		return "Reading a web page"
	case "sub_agent":
		return "Getting help from another agent"
	case "plan":
		return "Planning"
	case "shell":
		return botCommandName(t.Command)
	}
	switch name {
	case "update_steps", "TodoWrite", "update_plan":
		return "Planning"
	}
	return "Using a tool"
}

func botFileKind(p string) string {
	switch {
	case botSkillRe.MatchString(p):
		return "a skill"
	case botNotesRe.MatchString(p):
		return "its notes"
	}
	return "a file"
}

// botCommandName says what a shell command is for, by the first of its programs with a name here.
func botCommandName(command string) string {
	if i := strings.Index(command, "<<"); i >= 0 { // what a here-document holds is no command
		if j := strings.IndexByte(command[i:], '\n'); j >= 0 {
			command = command[:i+j]
		}
	}
	for _, seg := range strings.FieldsFunc(strings.ReplaceAll(command, "$(", ";"), func(r rune) bool { return strings.ContainsRune(";&|\n()`", r) }) {
		f := strings.Fields(seg)
		for len(f) > 0 && (strings.Contains(f[0], "=") || f[0] == "sudo" || f[0] == "env" || f[0] == "then" || f[0] == "do") {
			f = f[1:]
		}
		if len(f) > 0 {
			if name := botProgramName(path.Base(f[0]), f[1:], seg); name != "" {
				return name
			}
		}
	}
	return "Running a command"
}

func botProgramName(prog string, args []string, seg string) string {
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	switch prog {
	case "pdw":
		if arg(0) == "call" && strings.HasPrefix(arg(1), "skills__") {
			return "Reading a skill"
		}
		return "Searching your data"
	case "psql":
		return "Checking the database"
	case "intelligence":
		switch arg(0) {
		case "sql", "schema", "describe":
			return "Checking the database"
		case "workflow":
			return "Checking its work runs"
		case "bot":
			switch arg(1) {
			case "reply":
				return "Posting its reply"
			case "message", "delegate":
				return "Writing to another bot"
			case "notify":
				return "Sending you a notice"
			case "file":
				if arg(2) == "write" || arg(2) == "delete" {
					return "Updating its notes"
				}
				return "Reading its notes"
			case "goal":
				return "Updating its goal"
			case "routine":
				return "Checking its routines"
			}
		}
		return "Checking Intelligence"
	case "git", "gh":
		return "Checking the code"
	case "go", "make", "bun", "npm", "cargo", "pytest":
		if strings.Contains(seg, "test") || strings.Contains(seg, "check") {
			return "Running tests"
		}
		return "Building the code"
	case "curl", "wget":
		return "Checking a web page"
	case "cat", "head", "tail", "sed", "grep", "rg", "ls", "find", "awk", "jq", "wc", "tee":
		switch {
		case prog == "tee" || strings.Contains(strings.ReplaceAll(strings.ReplaceAll(seg, "2>", ""), ">/dev/null", ""), ">"):
			if botNotesRe.MatchString(seg) {
				return "Updating its notes"
			}
			return "Writing a file"
		case botSkillRe.MatchString(seg):
			return "Reading a skill"
		case botNotesRe.MatchString(seg):
			return "Reading its notes"
		}
		return "Looking through files"
	}
	return ""
}

// botFailure says in one plain sentence why a turn that ran has no reply, from its error.
func botFailure(detail string) string {
	d := strings.ToLower(detail)
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(d, w) })
	}
	_, provider := bot.DetectProviderError("", detail)
	switch {
	case has("overloaded", "error: 529", "error: 503", "high traffic", "unavailable (code"):
		return "The model was too busy to answer."
	case has("usage limit", "hit your limit", "quota", "error: 429", "too many requests", "resource_exhausted", "credit balance"):
		return "The model's usage limit was reached."
	case has("authenticat", "oauth", "/login", "invalid api key", "error: 401", "access token"):
		return "The bot is signed out of its model."
	case has("prompt is too long", "context length", "context window"):
		return "The conversation got too long for the model."
	case has("timed out", "deadline", "timeout"):
		return "It ran out of time before it could answer."
	case has("disconnected", "connection", "socket", "econn", "fetch failed"):
		return "The connection to the model was lost."
	case has("its agent", "went away", "container"):
		return "It stopped before it could answer."
	case provider || has("api error"):
		return "The model had a problem and could not answer."
	}
	return "Something went wrong before it could answer."
}
