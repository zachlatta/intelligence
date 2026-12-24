package hostclient

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Where a bot turn's replies stand in its agent's transcript (README, Bots: Reconciling): only what
// the agent wrote after its last `intelligence bot reply` is a final answer still to post. The
// server reads a Paseo turn's synced transcript with InspectBotReplyToolCall; a container turn's
// host reads its timeline with SummarizeContainerTimeline.

// BotReplyCallInfo summarizes what a single transcript `tool_call` proves about `intelligence bot
// reply` invocations in that call.
type BotReplyCallInfo struct {
	// ProvenReplyIDs are distinct bot message IDs parsed from JSON objects in detail.output with
	// role == "bot" and turnId == turnID.
	ProvenReplyIDs []int64
	// ExitCodeProven is the number of `intelligence bot reply` invocations whose success is
	// guaranteed by the shell tool call exiting 0 (not masked by a pipe, `;`, `||`, or `if`
	// condition, and not failed).
	ExitCodeProven int
	// ExitCodeProvenLoop is true when a non-failed for/while loop ran `intelligence bot reply` as
	// its body without masking its exit status.
	ExitCodeProvenLoop bool
	// HasAnyReplyCommand is true when any shell segment invokes `intelligence bot reply`,
	// regardless of exit code or status.
	HasAnyReplyCommand bool
}

// SummarizeContainerTimeline walks a container agent's timeline in transcript order and collects:
//   - Answer: last assistant text after the last proven or exit-code-proven reply call (also the
//     raw last assistant text when no reply call succeeded);
//   - ProvenReplyIDs & AnswerAfterProven: exact reply IDs observed in tool_call outputs and the
//     last assistant text strictly after the last such tool_call;
//   - ExitCodeReplyCalls, HasExitCodeLoop & AnswerAfterBoundary: extra exit-code-proven reply
//     invocations (not already counted by output IDs), whether a non-failed loop ran `bot reply`
//     with no later tool_call after the final text, and the last assistant text after any reply
//     boundary tool_call.
func SummarizeContainerTimeline(entries []paseo.TimelineEntry, turnID string) BotContainerFinish {
	var textAfterSucceeded, textAfterProven, textAfterBoundary string
	var provenIDs []int64
	seenIDs := map[int64]bool{}
	var extraExitCodeCalls int
	var hasLoop, afterLastTool bool
	for _, e := range entries {
		var it struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Item, &it) != nil {
			continue
		}
		switch it.Type {
		case "user_message":
			textAfterSucceeded = ""
			textAfterProven = ""
			textAfterBoundary = ""
			afterLastTool = false
		case "tool_call":
			afterLastTool = false
			info := InspectBotReplyToolCall(e.Item, turnID)
			if len(info.ProvenReplyIDs) > 0 {
				for _, id := range info.ProvenReplyIDs {
					if !seenIDs[id] {
						seenIDs[id] = true
						provenIDs = append(provenIDs, id)
					}
				}
				textAfterProven = ""
				textAfterSucceeded = ""
				textAfterBoundary = ""
			}
			if info.ExitCodeProven > 0 || info.ExitCodeProvenLoop {
				if extra := info.ExitCodeProven - len(info.ProvenReplyIDs); extra > 0 {
					extraExitCodeCalls += extra
				}
				if info.ExitCodeProvenLoop {
					hasLoop = true
				}
				textAfterSucceeded = ""
				textAfterBoundary = ""
			}
			if info.HasAnyReplyCommand {
				textAfterBoundary = ""
			}
		case "assistant_message", "error":
			if trimmed := strings.TrimSpace(it.Text); trimmed != "" {
				textAfterSucceeded = trimmed
				textAfterProven = trimmed
				textAfterBoundary = trimmed
				afterLastTool = true
			}
		}
	}
	return BotContainerFinish{
		Answer:              textAfterSucceeded,
		ProvenReplyIDs:      provenIDs,
		AnswerAfterProven:   textAfterProven,
		ExitCodeReplyCalls:  extraExitCodeCalls,
		HasExitCodeLoop:     hasLoop && afterLastTool,
		AnswerAfterBoundary: textAfterBoundary,
		HasReplyMeta:        true,
	}
}

// InspectBotReplyToolCall inspects one Paseo transcript `tool_call` JSON item for proven bot reply
// output IDs and shell `intelligence bot reply` invocations.
func InspectBotReplyToolCall(item []byte, turnID string) BotReplyCallInfo {
	var it struct {
		Type   string          `json:"type"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
		Detail struct {
			Type     string          `json:"type"`
			Command  string          `json:"command"`
			ExitCode *int            `json:"exitCode"`
			Output   json.RawMessage `json:"output"`
		} `json:"detail"`
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if json.Unmarshal(item, &it) != nil {
		return BotReplyCallInfo{}
	}
	if it.Type != "" && it.Type != "tool_call" {
		return BotReplyCallInfo{}
	}
	var out BotReplyCallInfo
	if turnID != "" {
		out.ProvenReplyIDs = extractReplyIDs(it.Detail.Output, turnID)
	}
	if it.Detail.Type != "" && it.Detail.Type != "shell" {
		return out
	}
	cmd := cmp.Or(it.Detail.Command, it.Input.Command)
	anyCmd, provenCount, provenLoop := analyzeBotReplyCommand(cmd, 0)
	out.HasAnyReplyCommand = anyCmd
	failed := strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error") ||
		(it.Detail.ExitCode != nil && *it.Detail.ExitCode != 0)
	if !failed {
		if errRaw := strings.TrimSpace(string(it.Error)); errRaw != "" && errRaw != "null" && errRaw != `""` {
			failed = true
		}
	}
	if !failed && outputHasNonZeroExitHeader(it.Detail.Output) {
		failed = true
	}
	if !failed {
		out.ExitCodeProven = provenCount
		out.ExitCodeProvenLoop = provenLoop
	}
	return out
}

// unwrapToolOutputText returns the textual content of a shell tool_call's detail.output field.
func unwrapToolOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Output json.RawMessage `json:"output"`
	}
	if json.Unmarshal(raw, &obj) == nil && len(obj.Output) > 0 {
		if json.Unmarshal(obj.Output, &s) == nil {
			return s
		}
		return string(obj.Output)
	}
	return string(raw)
}

func outputHasNonZeroExitHeader(raw json.RawMessage) bool {
	s := unwrapToolOutputText(raw)
	if s == "" {
		return false
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if rest, ok := strings.CutPrefix(line, "Command exited with code "); ok {
			code := strings.TrimSuffix(strings.TrimSpace(rest), ".")
			return code != "0"
		}
		if rest, ok := strings.CutPrefix(line, "Exit code: "); ok {
			return strings.TrimSpace(rest) != "0"
		}
		if !strings.HasPrefix(line, "Created At: ") && !strings.HasPrefix(line, "Completed At: ") {
			break
		}
	}
	return false
}

// extractReplyIDs parses all JSON objects in a shell tool call's output and returns the
// distinct message IDs whose object has role == "bot" and turnId == turnID.
func extractReplyIDs(raw json.RawMessage, turnID string) []int64 {
	if turnID == "" || len(raw) == 0 {
		return nil
	}
	s := unwrapToolOutputText(raw)
	if !strings.Contains(s, turnID) {
		return nil
	}
	var ids []int64
	seen := map[int64]bool{}
	for i := 0; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(s[i:]))
		var msg struct {
			ID     int64  `json:"id"`
			Role   string `json:"role"`
			TurnID string `json:"turnId"`
		}
		if err := dec.Decode(&msg); err != nil {
			continue
		}
		if msg.ID > 0 && msg.Role == "bot" && msg.TurnID == turnID && !seen[msg.ID] {
			seen[msg.ID] = true
			ids = append(ids, msg.ID)
		}
		if adv := int(dec.InputOffset()); adv > 1 {
			i += adv - 1
		}
	}
	return ids
}

type shellSeg struct {
	text   string
	nextOp string // "", ";", "\n", "&&", "||", "|", "&"
	substs []string
}

func isClosingKeyword(seg string) bool {
	fields := strings.Fields(seg)
	if len(fields) == 0 {
		return true
	}
	for _, f := range fields {
		switch f {
		case "fi", "done", "}", ")", ";;":
		default:
			return false
		}
	}
	return true
}

type loopKind int

const (
	loopFor loopKind = iota + 1
	loopWhile
	loopUntil
)

type loopEntry struct {
	kind     loopKind
	nonEmpty bool // for `for`: true when item list is explicitly non-empty with no globs/vars
}

func replaceCmdSubsts(s string) string {
	if !strings.Contains(s, "$(") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			b.WriteByte(c)
			escaped = true
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			b.WriteByte(c)
			escaped = true
			continue
		}
		if quote != '\'' && c == '$' && i+1 < len(s) && s[i+1] == '(' {
			if _, endIdx, ok := extractCmdSubst(s, i+2); ok {
				b.WriteString("$x")
				i = endIdx
				continue
			}
		}
		if quote != 0 {
			b.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
		}
		b.WriteByte(c)
	}
	return b.String()
}

func forHasLiteralItems(words []string) bool {
	if len(words) < 4 || words[2] != "in" {
		return false
	}
	for _, item := range words[3:] {
		if item == "" || strings.ContainsAny(item, "*?[$`") {
			return false
		}
	}
	return true
}

func isBotReplyInvocation(stripped []string) (isReply bool, hasHelp bool) {
	if len(stripped) < 3 {
		return false, false
	}
	prog := stripped[0]
	if slash := strings.LastIndex(prog, "/"); slash >= 0 {
		prog = prog[slash+1:]
	}
	if prog != "intelligence" {
		return false, false
	}
	var sub []string
	afterDashDash := false
	for _, tok := range stripped[1:] {
		if !afterDashDash {
			if tok == "--" {
				afterDashDash = true
				continue
			}
			if tok == "-h" || tok == "--help" || tok == "-help" {
				hasHelp = true
				continue
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
		}
		if len(sub) < 2 {
			sub = append(sub, tok)
		}
	}
	return len(sub) == 2 && sub[0] == "bot" && sub[1] == "reply", hasHelp
}

// analyzeBotReplyCommand analyzes a shell command string and reports:
//   - anyCmd: whether any command segment invokes `intelligence bot reply` (excluding `--help`/`-h`);
//   - provenCount: how many `intelligence bot reply` invocations are guaranteed to have run and
//     exited 0 when the whole command exits 0 (strictly unconditional replies or pure `&&` chains
//     running to the end of the command, never after `||`, inside `if`/`else`/`case`, negated `!`,
//     in an `until` condition with `||`, or with `--help`/`-h`);
//   - provenLoop: whether a non-masked `for` loop with explicit literal items runs `intelligence bot
//     reply` unconditionally as its final command.
func analyzeBotReplyCommand(command string, depth int) (anyCmd bool, provenCount int, provenLoop bool) {
	if depth > 3 || strings.TrimSpace(command) == "" {
		return false, 0, false
	}
	segs := splitShellSegments(command)
	var errexit, pipefail bool
	var loopStack []loopEntry
	inLoopCond := false
	inUntilCond := false
	ifDepth := 0
	caseDepth := 0
	groupDepth := 0
	afterOrInList := false
	negatedPipeline := false
	sawEarlyExit := false

	// segExitPreserved reports whether segment i's non-zero exit code cannot be masked by later
	// segments (assuming the overall command exited 0). Walks through `&&` chains so a later `||`
	// or `; cmd` masks every earlier command in the chain.
	segExitPreserved := func(i int) bool {
		for j := i; j < len(segs); j++ {
			switch segs[j].nextOp {
			case "":
				return true
			case "&&":
				continue
			case "||", "&":
				return false
			case "|":
				if !pipefail {
					return false
				}
				continue
			case ";", "\n":
				continued := false
				for j+1 < len(segs) && isClosingKeyword(segs[j+1].text) {
					j++
					switch segs[j].nextOp {
					case "":
						return true
					case "&&":
						continued = true
					case "||", "&":
						return false
					case "|":
						if !pipefail {
							return false
						}
						continued = true
					case ";", "\n":
						continue
					default:
						return false
					}
					if continued {
						break
					}
				}
				if continued {
					continue
				}
				if j+1 >= len(segs) {
					return true
				}
				return errexit && groupDepth == 0
			default:
				return false
			}
		}
		return true
	}

	// untilCondPreserved reports whether segment i is part of a pure `until <cond>; do ...; done`
	// condition whose loop can only terminate with exit 0 once segment i returns 0 (no `||` in the
	// condition, no later command before `do`, and no `break`/`exit`/`return` in the loop body).
	untilCondPreserved := func(i int) bool {
		doIdx := -1
		for j := i; j < len(segs); j++ {
			switch segs[j].nextOp {
			case "&&":
				continue
			case "|":
				if !pipefail {
					return false
				}
				continue
			case ";", "\n":
				if j+1 < len(segs) {
					nextWords := splitShellWords(segs[j+1].text)
					if len(nextWords) > 0 && strings.TrimLeft(nextWords[0], "({") == "do" {
						doIdx = j + 1
					}
				}
				if doIdx < 0 {
					return false
				}
			default:
				return false
			}
			break
		}
		if doIdx < 0 {
			return false
		}
		loopDepth := 1
		for k := doIdx; k < len(segs) && loopDepth > 0; k++ {
			for _, raw := range splitShellWords(segs[k].text) {
				w := strings.TrimLeft(raw, "({")
				switch w {
				case "for", "while", "until":
					loopDepth++
				case "done":
					loopDepth--
				case "break", "exit", "return":
					return false
				}
			}
		}
		return loopDepth == 0
	}

	for i, seg := range segs {
		prevOp := ""
		if i > 0 {
			prevOp = segs[i-1].nextOp
		}
		switch prevOp {
		case "", ";", "\n", "&":
			afterOrInList = false
		case "||":
			afterOrInList = true
		}
		if prevOp != "|" {
			negatedPipeline = false
		}

		words := splitShellWords(replaceCmdSubsts(seg.text))
		// Update grouping depth for leading `(` / `{` and scan leading control-flow keywords.
		k := 0
		for k < len(words) {
			raw := words[k]
			for len(raw) > 0 && (raw[0] == '(' || raw[0] == '{') {
				groupDepth++
				raw = raw[1:]
			}
			if raw == "" {
				k++
				continue
			}
			switch raw {
			case "if":
				ifDepth++
				k++
				continue
			case "elif", "then", "else":
				k++
				continue
			case "fi":
				if ifDepth > 0 {
					ifDepth--
				}
				k++
				continue
			case "case":
				caseDepth++
				k++
				continue
			case "esac":
				if caseDepth > 0 {
					caseDepth--
				}
				k++
				continue
			case "for":
				loopStack = append(loopStack, loopEntry{kind: loopFor, nonEmpty: forHasLiteralItems(words[k:])})
				k = len(words)
				continue
			case "while":
				loopStack = append(loopStack, loopEntry{kind: loopWhile})
				inLoopCond = true
				k++
				continue
			case "until":
				loopStack = append(loopStack, loopEntry{kind: loopUntil})
				inUntilCond = true
				k++
				continue
			case "do":
				inLoopCond = false
				inUntilCond = false
				k++
				continue
			case "done":
				if len(loopStack) > 0 {
					loopStack = loopStack[:len(loopStack)-1]
				}
				inLoopCond = false
				inUntilCond = false
				k++
				continue
			case "!":
				negatedPipeline = true
				k++
				continue
			case "}", ")", ";;":
				if raw != ";;" && groupDepth > 0 {
					groupDepth--
				}
				k++
				continue
			}
			break
		}
		var rem []string
		if k < len(words) {
			rem = words[k:]
		}
		// Adjust groupDepth for any trailing `)` / `}` after processing this segment.
		closeGroups := 0
		for _, raw := range rem {
			for idx := len(raw) - 1; idx >= 0 && (raw[idx] == ')' || raw[idx] == '}'); idx-- {
				closeGroups++
			}
		}

		preserved := segExitPreserved(i)
		unconditional := ifDepth == 0 && caseDepth == 0 && !afterOrInList && !negatedPipeline && !sawEarlyExit

		// Inspect any `$(...)` command substitutions inside this segment. Only a pure variable
		// assignment (`out=$(...)` with no command) preserves the substitution's exit status.
		pureAssign := len(rem) > 0
		for _, w := range rem {
			if !isEnvAssignment(strings.TrimRight(w, ")}")) {
				pureAssign = false
				break
			}
		}
		for _, sub := range seg.substs {
			sAny, sCount, sLoop := analyzeBotReplyCommand(sub, depth+1)
			if sAny {
				anyCmd = true
			}
			if pureAssign && preserved && unconditional && !inLoopCond && !inUntilCond && len(loopStack) == 0 {
				provenCount += sCount
				provenLoop = provenLoop || sLoop
			}
		}

		if len(rem) > 0 {
			cmd0 := strings.TrimRight(rem[0], ")}")
			if cmd0 == "exit" || cmd0 == "return" {
				sawEarlyExit = true
			}
			if cmd0 == "set" && unconditional && len(loopStack) == 0 {
				for j := 1; j < len(rem); j++ {
					w := rem[j]
					if strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.Contains(w, "e") {
						errexit = true
					} else if strings.HasPrefix(w, "+") && !strings.HasPrefix(w, "++") && strings.Contains(w, "e") {
						errexit = false
					}
					if w == "-o" && j+1 < len(rem) {
						switch rem[j+1] {
						case "errexit":
							errexit = true
						case "pipefail":
							pipefail = true
						}
						j++
					} else if w == "+o" && j+1 < len(rem) {
						switch rem[j+1] {
						case "errexit":
							errexit = false
						case "pipefail":
							pipefail = false
						}
						j++
					}
				}
			} else {
				inLiteralForBody := len(loopStack) > 0 && loopStack[len(loopStack)-1].kind == loopFor &&
					loopStack[len(loopStack)-1].nonEmpty && !inLoopCond && !inUntilCond
				inAnyLoopBody := len(loopStack) > 0 && !inLoopCond && !inUntilCond

				stripped, stripNeg := stripCommandPrefixes(rem)
				if stripNeg {
					negatedPipeline = true
					unconditional = false
				}
				if len(stripped) >= 3 {
					prog := stripped[0]
					if slash := strings.LastIndex(prog, "/"); slash >= 0 {
						prog = prog[slash+1:]
					}
					if prog == "sh" || prog == "bash" || prog == "zsh" || prog == "dash" {
						for j := 1; j+1 < len(stripped); j++ {
							if strings.HasPrefix(stripped[j], "-") && strings.Contains(stripped[j], "c") {
								sAny, sCount, sLoop := analyzeBotReplyCommand(stripped[j+1], depth+1)
								if sAny {
									anyCmd = true
								}
								if unconditional && !inLoopCond {
									switch {
									case inUntilCond:
										if untilCondPreserved(i) && (sCount > 0 || sLoop) {
											provenCount++
										}
									case inLiteralForBody:
										if preserved && (sCount > 0 || sLoop) {
											provenLoop = true
										}
									case !inAnyLoopBody && preserved:
										provenCount += sCount
										provenLoop = provenLoop || sLoop
									}
								}
								break
							}
						}
					} else if isReply, hasHelp := isBotReplyInvocation(stripped); isReply && !hasHelp {
						anyCmd = true
						if unconditional && !inLoopCond {
							switch {
							case inUntilCond:
								if untilCondPreserved(i) {
									provenCount++
								}
							case inLiteralForBody:
								if preserved {
									provenLoop = true
								}
							case !inAnyLoopBody && preserved:
								provenCount++
							}
						}
					}
				}
			}
		}

		groupDepth -= closeGroups
		if groupDepth < 0 {
			groupDepth = 0
		}
	}
	return anyCmd, provenCount, provenLoop
}

// stripCommandPrefixes strips leading shell keywords, grouping tokens, env assignments, and common
// command wrappers (env, command, exec, nohup, nice, timeout, stdbuf, setsid) so the actual
// invoked command stands at index 0. It also reports whether a negation (`!`) was stripped.
func stripCommandPrefixes(words []string) ([]string, bool) {
	negated := false
	for len(words) > 0 {
		w := strings.TrimLeft(words[0], "({")
		if w == "" {
			words = words[1:]
			continue
		}
		words[0] = w
		if isEnvAssignment(w) {
			words = words[1:]
			continue
		}
		switch w {
		case "!":
			negated = true
			words = words[1:]
			continue
		case "if", "then", "elif", "else", "do", "while", "until", "time", "nohup":
			words = words[1:]
			continue
		case "command", "setsid":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				if words[0] == "--" {
					words = words[1:]
					break
				}
				words = words[1:]
			}
			continue
		case "exec":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if flag == "-a" && len(words) > 0 {
					words = words[1:]
				}
			}
			continue
		case "env":
			words = words[1:]
			for len(words) > 0 {
				if words[0] == "--" {
					words = words[1:]
					break
				}
				if strings.HasPrefix(words[0], "-") {
					flag := words[0]
					words = words[1:]
					if (flag == "-u" || flag == "-C" || flag == "-S") && len(words) > 0 {
						words = words[1:]
					}
					continue
				}
				if isEnvAssignment(words[0]) {
					words = words[1:]
					continue
				}
				break
			}
			continue
		case "nice":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if flag == "-n" && len(words) > 0 {
					words = words[1:]
				}
			}
			continue
		case "timeout":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if (flag == "-k" || flag == "-s" || flag == "--kill-after" || flag == "--signal") && len(words) > 0 {
					words = words[1:]
				}
			}
			// Drop the mandatory <duration> argument of timeout.
			if len(words) > 0 {
				words = words[1:]
			}
			continue
		case "stdbuf":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if (flag == "-i" || flag == "-o" || flag == "-e") && len(words) > 0 {
					words = words[1:]
				}
			}
			continue
		}
		break
	}
	return words, negated
}

func isEnvAssignment(w string) bool {
	k, _, ok := strings.Cut(w, "=")
	if !ok || k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

type pendingHeredoc struct {
	delim     string
	stripTabs bool
}

// splitShellSegments splits a shell script into operator-tagged command segments while respecting
// single and double quotes, shell comments (`# ...`), heredoc bodies (`<<EOF`, `<<'EOF'`, `<<-EOF`),
// and `$(...)` command substitutions.
func splitShellSegments(s string) []shellSeg {
	var out []shellSeg
	var cur strings.Builder
	var curSubsts []string
	var pending []pendingHeredoc
	var quote byte
	escaped := false
	atWordStart := true

	flush := func(op string) {
		seg := strings.TrimSpace(cur.String())
		if seg != "" || len(curSubsts) > 0 {
			out = append(out, shellSeg{text: seg, nextOp: op, substs: curSubsts})
		} else if len(out) > 0 && op != "" && out[len(out)-1].nextOp == "" {
			out[len(out)-1].nextOp = op
		}
		cur.Reset()
		curSubsts = nil
		atWordStart = true
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			atWordStart = false
			continue
		}
		if quote == 0 && c == '\\' {
			cur.WriteByte(c)
			escaped = true
			atWordStart = false
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		// Record `$(...)` command substitutions outside single quotes so commands inside
		// `out=$(intelligence bot reply ...)` are analyzed with the enclosing segment's exit rules.
		if quote != '\'' && c == '$' && i+1 < len(s) && s[i+1] == '(' {
			if inner, endIdx, ok := extractCmdSubst(s, i+2); ok {
				curSubsts = append(curSubsts, inner)
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
				atWordStart = false
				continue
			}
		}
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			atWordStart = false
			continue
		}
		// Unquoted `#` at a word boundary starts a shell comment through the end of the line.
		if c == '#' && atWordStart {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			i-- // let the loop handle '\n' if present
			continue
		}
		// Heredoc operator `<<` or `<<-` (not here-string `<<<`).
		if c == '<' && i+1 < len(s) && s[i+1] == '<' && (i+2 >= len(s) || s[i+2] != '<') {
			j := i + 2
			stripTabs := false
			if j < len(s) && s[j] == '-' {
				stripTabs = true
				j++
			}
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			delim, next := readHeredocDelim(s, j)
			if delim != "" {
				pending = append(pending, pendingHeredoc{delim: delim, stripTabs: stripTabs})
			}
			cur.WriteString(s[i:next])
			i = next - 1
			atWordStart = false
			continue
		}
		if c == '&' && i+1 < len(s) && s[i+1] == '&' {
			flush("&&")
			i++
			continue
		}
		if c == '|' && i+1 < len(s) && s[i+1] == '|' {
			flush("||")
			i++
			continue
		}
		if c == ';' {
			flush(";")
			continue
		}
		if c == '|' {
			flush("|")
			continue
		}
		if c == '&' {
			// Do not split redirections like `2>&1` or `&>/dev/null`.
			prevIsRedir := i > 0 && (s[i-1] == '>' || s[i-1] == '<')
			nextIsRedir := i+1 < len(s) && s[i+1] == '>'
			if prevIsRedir || nextIsRedir {
				cur.WriteByte(c)
				atWordStart = false
				continue
			}
			flush("&")
			continue
		}
		if c == '\n' {
			flush("\n")
			if len(pending) > 0 {
				i = skipHeredocBodies(s, i+1, pending) - 1
				pending = nil
			}
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '(' || c == '{' {
			atWordStart = true
		} else {
			atWordStart = false
		}
		cur.WriteByte(c)
	}
	flush("")
	return out
}

func readHeredocDelim(s string, start int) (delim string, next int) {
	var b strings.Builder
	var quote byte
	escaped := false
	i := start
	for i < len(s) {
		c := s[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			i++
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				b.WriteByte(c)
			}
			i++
			continue
		}
		if c == '\\' {
			escaped = true
			i++
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '&' || c == '|' || c == '<' || c == '>' || c == '(' || c == ')' {
			break
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), i
}

func skipHeredocBodies(s string, pos int, list []pendingHeredoc) int {
	for _, hd := range list {
		for pos < len(s) {
			nl := strings.IndexByte(s[pos:], '\n')
			var line string
			if nl < 0 {
				line = s[pos:]
				pos = len(s)
			} else {
				line = s[pos : pos+nl]
				pos = pos + nl + 1
			}
			line = strings.TrimSuffix(line, "\r")
			if hd.stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == hd.delim {
				break
			}
		}
	}
	return pos
}

func extractCmdSubst(s string, start int) (inner string, endIdx int, ok bool) {
	depth := 1
	var quote byte
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return s[start:i], i, true
			}
		}
	}
	return "", 0, false
}

func splitShellWords(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inWord := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			inWord = true
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			inWord = true
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			inWord = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
			continue
		}
		cur.WriteByte(c)
		inWord = true
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}
