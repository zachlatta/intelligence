package botguard

import (
	"regexp"
	"strings"
)

// A reader of shell scripts that knows which words are commands and which are text: quotes, comments, heredocs,
// substitutions, pipes and lists. It reads what sh, bash and zsh share, and runs nothing.

type partKind int

const (
	literal partKind = iota
	variable
	substitution // $(...), `...`, <(...) and >(...): text is the script in it
)

type part struct {
	kind   partKind
	text   string // the literal, the variable's name, or the script
	or     string // ${name:-or}
	quoted bool
}

type word []part

// heredoc is what << or <<< gives a command to read.
type heredoc struct {
	until string // the line that ends it; empty for <<<
	raw   bool   // its delimiter was quoted
	tabs  bool   // <<-
	body  word
}

// simple is one command, or one compound that holds others: a group, an if or a case.
type simple struct {
	words    []word
	doc      *heredoc
	in, out  word   // the files of < and >
	pipeNext bool   // its output is the next one's input
	after    string // the && or || that it stands behind
	not      bool   // behind !
	loop     bool   // in the body of a loop
	defines  string // the function that this defines, with body

	compound compound
	body     []simple // of a function or a group
	branches []branch
	subject  word // of a case
}

type compound int

const (
	none      compound = iota
	braces             // { ...; }
	subshell           // ( ... )
	condition          // if: each branch has its test, but for else
	choice             // case: each branch has its patterns
)

type branch struct {
	test     []simple
	patterns []word
	body     []simple
	falls    bool // it ends in ;&, and goes on with the next one's body
}

type reader struct {
	src     string
	pos     int
	pending []*heredoc
	bad     bool // a quote or bracket is left open
}

const maxScript = 1 << 20

// parse reads src into its commands. ok is false when src does not read as a script.
func parse(src string) (cmds []simple, ok bool) {
	if len(src) > maxScript {
		return nil, false
	}
	r := &reader{src: src}
	cmds, _ = r.list(0, "")
	return cmds, !r.bad
}

func (r *reader) peek(s string) bool { return strings.HasPrefix(r.src[r.pos:], s) }
func (r *reader) end() bool          { return r.pos >= len(r.src) }

var functionName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_:.-]*$`)

// openers begin a command and are none: what follows them is one.
var openers = map[string]bool{"while": true, "until": true, "do": true, "done": true, "then": true, "elif": true, "else": true, "fi": true, "esac": true, "}": true, "coproc": true}

const maxDepth = 24

// The ends of a list inside a compound. armEnds is one of a case.
const (
	groupEnds    = " } "
	subshellEnds = " ) "
	testEnds     = " then "
	thenEnds     = " elif else fi "
	elseEnds     = " fi "
	armEnds      = " esac ;; ;& ;;& "
)

// list reads commands up to one of the words in ends, or to the end of the source for "", and returns which it was.
func (r *reader) list(depth int, ends string) (out []simple, ended string) {
	var cur simple
	if depth > maxDepth {
		r.bad = true
		return nil, ""
	}
	loops, not, after := 0, false, ""
	flush := func(pipe bool, next string) {
		if len(cur.words) > 0 || cur.doc != nil || cur.defines != "" || cur.compound != none {
			cur.pipeNext, cur.after, cur.not, cur.loop = pipe, after, not, loops > 0
			out = append(out, cur)
			after, not = next, false
		}
		cur = simple{}
	}
	stops := func(s string) bool { return ends != "" && strings.Contains(ends, " "+s+" ") }
	for !r.end() && !r.bad {
		starts := len(cur.words) == 0 && cur.compound == none && cur.defines == ""
		switch c := r.src[r.pos]; {
		case c == ' ' || c == '\t' || c == '\r':
			r.pos++
		case r.peek("\\\n"):
			r.pos += 2
		case c == '\n':
			r.pos++
			flush(false, "")
			r.heredocs()
		case c == '#':
			for !r.end() && r.src[r.pos] != '\n' {
				r.pos++
			}
		case r.peek("((") && starts:
			r.pos += 2
			r.arithmetic()
		case r.peek("||") || r.peek("&&"):
			op := r.src[r.pos : r.pos+2]
			r.pos += 2
			flush(false, op)
		case r.peek(";;") || r.peek(";&"):
			op := ";;&"
			if !r.peek(op) {
				op = r.src[r.pos : r.pos+2]
			}
			r.pos += len(op)
			flush(false, "")
			if stops(op) {
				return out, op
			}
		case r.peek("|&"):
			r.pos += 2
			flush(true, "")
		case r.peek("&>"):
			r.pos++
		case c == '|':
			r.pos++
			flush(true, "")
		case c == ';' || c == '&':
			r.pos++
			flush(false, "")
		case c == '(':
			r.pos++
			name := plain(cur.words, 0)
			switch {
			case starts:
				cur.compound = subshell
				cur.body, _ = r.nested(depth, subshellEnds)
			case len(cur.words) == 1 && functionName.MatchString(name) && r.closes():
				cur = simple{defines: name}
				if r.brace() {
					cur.body, _ = r.nested(depth, groupEnds)
				}
				flush(false, "")
			default: // NAME=(a list of words)
				r.balanced()
			}
		case c == ')':
			r.pos++
			flush(false, "")
			if stops(")") {
				return out, ")"
			}
		case r.peek("<(") || r.peek(">("):
			cur.words = append(cur.words, r.word())
		case c == '<' || c == '>':
			r.redirect(&cur)
		default:
			start := r.pos
			w := r.word()
			if r.pos == start { // never go round in place
				r.pos++
				continue
			}
			t := ""
			if len(w) == 1 && w[0].kind == literal && !w[0].quoted {
				t = w[0].text
			}
			if t != "" && !r.end() && (r.src[r.pos] == '<' || r.src[r.pos] == '>') && isDigits(t) {
				continue // the number of a redirect
			}
			if !starts || t == "" {
				cur.words = append(cur.words, w)
				continue
			}
			switch {
			case stops(t):
				flush(false, "")
				return out, t
			case t == "!":
				not = !not
			case t == "{":
				cur.compound = braces
				cur.body, _ = r.nested(depth, groupEnds)
			case t == "if":
				cur.compound = condition
				cur.branches = r.conditions(depth)
			case t == "case":
				r.space()
				cur.compound, cur.subject = choice, r.word()
				cur.branches = r.arms(depth)
			case t == "function":
				r.space()
				name := r.word()
				r.space()
				if r.peek("(") {
					r.pos++
					r.closes()
				}
				cur = simple{defines: plain([]word{name}, 0)}
				if r.brace() {
					cur.body, _ = r.nested(depth, groupEnds)
				}
				flush(false, "")
			case openers[t]:
				if t == "do" {
					loops++
				} else if t == "done" {
					loops--
				}
			default:
				cur.words = append(cur.words, w)
			}
		}
	}
	flush(false, "")
	if ends != "" {
		r.bad = true
	}
	return out, ""
}

func (r *reader) nested(depth int, ends string) ([]simple, string) { return r.list(depth+1, ends) }

// conditions reads the rest of an if, up to its fi.
func (r *reader) conditions(depth int) []branch {
	var out []branch
	for end := "elif"; !r.bad; {
		var b branch
		if end == "else" {
			b.body, _ = r.nested(depth, elseEnds)
			return append(out, b)
		}
		b.test, _ = r.nested(depth, testEnds)
		b.body, end = r.nested(depth, thenEnds)
		if out = append(out, b); end == "fi" {
			break
		}
	}
	return out
}

// arms reads the rest of a case behind its subject, up to its esac.
func (r *reader) arms(depth int) []branch {
	var out []branch
	r.blank()
	if plain([]word{r.word()}, 0) != "in" {
		r.bad = true
	}
	for !r.bad {
		r.blank()
		bracket := r.peek("(")
		if bracket {
			r.pos++
			r.blank()
		}
		var b branch
		for !r.bad {
			w := r.word()
			if !bracket && len(b.patterns) == 0 && plain([]word{w}, 0) == "esac" {
				return out
			}
			b.patterns = append(b.patterns, w)
			r.blank()
			if r.peek("|") {
				r.pos++
				r.blank()
				continue
			}
			if !r.peek(")") || len(w) == 0 {
				r.bad = true
				return out
			}
			r.pos++
			break
		}
		var end string
		b.body, end = r.nested(depth, armEnds)
		b.falls = end == ";&"
		if out = append(out, b); end == "esac" {
			return out
		}
	}
	return out
}

// blank goes past space and comments.
func (r *reader) blank() {
	for r.space(); r.peek("#"); r.space() {
		for !r.end() && r.src[r.pos] != '\n' {
			r.pos++
		}
	}
}

func isDigits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func (r *reader) space() {
	for !r.end() && strings.IndexByte(" \t\r\n", r.src[r.pos]) >= 0 {
		r.pos++
	}
}

// closes reads a function's closing bracket, and brace its opening brace.
func (r *reader) closes() bool {
	r.space()
	if !r.peek(")") {
		return false
	}
	r.pos++
	return true
}

func (r *reader) brace() bool {
	at := r.pos
	r.space()
	if !r.peek("{") {
		r.pos = at
		return false
	}
	r.pos++
	return true
}

// arithmetic goes past the end of (( ... )).
func (r *reader) arithmetic() {
	for depth := 2; depth > 0; r.pos++ {
		if r.end() {
			r.bad = true
			return
		}
		switch r.src[r.pos] {
		case '(':
			depth++
		case ')':
			depth--
		}
	}
}

func (r *reader) redirect(cur *simple) {
	op := ""
	for _, o := range []string{"<<<", "<<-", "<<", "<>", "<&", "<", ">>", ">|", ">&", ">"} {
		if r.peek(o) {
			op = o
			break
		}
	}
	r.pos += len(op)
	for !r.end() && (r.src[r.pos] == ' ' || r.src[r.pos] == '\t') {
		r.pos++
	}
	w := r.word()
	switch op {
	case "<<<":
		cur.doc = &heredoc{body: w}
	case "<<", "<<-":
		d := &heredoc{tabs: op == "<<-"}
		for _, p := range w {
			d.until += p.text
			d.raw = d.raw || p.quoted
		}
		if d.until == "" {
			r.bad = true
			return
		}
		cur.doc = d
		r.pending = append(r.pending, d)
	case "<":
		cur.in = w
	case ">", ">>", ">|":
		cur.out = w
	}
}

// heredocs reads the bodies that the line just ended announced.
func (r *reader) heredocs() {
	for _, d := range r.pending {
		var b strings.Builder
		for !r.end() {
			line, rest, more := strings.Cut(r.src[r.pos:], "\n")
			r.pos = len(r.src) - len(rest)
			if !more {
				r.pos = len(r.src)
			}
			if d.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if strings.TrimSuffix(line, "\r") == d.until {
				break
			}
			b.WriteString(line + "\n")
		}
		if d.raw {
			d.body = word{{kind: literal, text: b.String(), quoted: true}}
			continue
		}
		in := &reader{src: b.String()}
		d.body = in.double(true)
		if in.bad { // text with a bracket or a backtick of its own
			d.body = word{{kind: literal, text: b.String(), quoted: true}}
		}
	}
	r.pending = nil
}

const wordEnds = " \t\r\n;&|()<>"

func (r *reader) word() word {
	var w word
	add := func(text string, quoted bool) {
		if n := len(w); n > 0 && w[n-1].kind == literal && w[n-1].quoted == quoted {
			w[n-1].text += text
			return
		}
		w = append(w, part{kind: literal, text: text, quoted: quoted})
	}
	for !r.end() && !r.bad {
		c := r.src[r.pos]
		switch {
		case r.peek("<(") || r.peek(">("):
			if len(w) > 0 {
				return w
			}
			r.pos += 2
			w = append(w, part{kind: substitution, text: r.balanced(), quoted: true})
		case strings.IndexByte(wordEnds, c) >= 0:
			return w
		case c == '\\':
			switch {
			case r.pos+1 >= len(r.src):
				add("\\", false)
				r.pos++
			case r.src[r.pos+1] == '\n':
				r.pos += 2
			default:
				add(r.src[r.pos+1:r.pos+2], true)
				r.pos += 2
			}
		case c == '\'':
			i := strings.IndexByte(r.src[r.pos+1:], '\'')
			if i < 0 {
				r.bad = true
				return w
			}
			add(r.src[r.pos+1:r.pos+1+i], true)
			r.pos += i + 2
		case r.peek("$'"):
			r.pos += 2
			add(r.ansi(), true)
		case c == '"' || r.peek(`$"`):
			r.pos += 1 + strings.IndexByte(r.src[r.pos:], '"')
			parts := r.double(false)
			if len(parts) == 0 {
				add("", true)
			}
			w = append(w, parts...)
		case c == '$' || c == '`':
			if p, ok := r.expansion(false); ok {
				w = append(w, p)
			} else {
				add(string(c), false)
				r.pos++
			}
		default:
			add(string(c), false)
			r.pos++
		}
	}
	return w
}

// ansi reads the rest of $'...'.
func (r *reader) ansi() string {
	var b strings.Builder
	for !r.end() {
		c := r.src[r.pos]
		r.pos++
		switch {
		case c == '\'':
			return b.String()
		case c == '\\' && !r.end():
			e := r.src[r.pos]
			r.pos++
			switch e {
			case 'n':
				e = '\n'
			case 't':
				e = '\t'
			}
			b.WriteByte(e)
		default:
			b.WriteByte(c)
		}
	}
	r.bad = true
	return ""
}

// double reads the rest of "...", or with whole a text to its end, as an unquoted heredoc is read.
func (r *reader) double(whole bool) word {
	var w word
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			w = append(w, part{kind: literal, text: b.String(), quoted: true})
			b.Reset()
		}
	}
	for !r.end() && !r.bad {
		c := r.src[r.pos]
		switch {
		case c == '"' && !whole:
			r.pos++
			flush()
			return w
		case c == '\\' && r.pos+1 < len(r.src):
			e := r.src[r.pos+1]
			switch {
			case e == '\n':
			case e == '$' || e == '`' || e == '\\' || e == '"' && !whole:
				b.WriteByte(e)
			default:
				b.WriteString(r.src[r.pos : r.pos+2])
			}
			r.pos += 2
		case c == '$' || c == '`':
			if p, ok := r.expansion(true); ok {
				flush()
				w = append(w, p)
			} else {
				b.WriteByte(c)
				r.pos++
			}
		default:
			b.WriteByte(c)
			r.pos++
		}
	}
	flush()
	if !whole {
		r.bad = true
	}
	return w
}

var (
	varName  = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*|[0-9@*#?$!-])`)
	varBrace = regexp.MustCompile(`^[=~]?([A-Za-z_][A-Za-z0-9_]*|[0-9@*#])(?::?([-=?])([^{}$` + "`" + `]*))?$`)
)

// expansion reads what $ or a backtick begins, if it begins something.
func (r *reader) expansion(quoted bool) (part, bool) {
	switch {
	case r.peek("`"):
		var b strings.Builder
		for i := r.pos + 1; i < len(r.src); i++ {
			if r.src[i] == '`' {
				r.pos = i + 1
				return part{kind: substitution, text: b.String(), quoted: quoted}, true
			}
			if r.src[i] == '\\' && i+1 < len(r.src) && strings.IndexByte("`\\$", r.src[i+1]) >= 0 {
				i++
			}
			b.WriteByte(r.src[i])
		}
		r.bad = true
		return part{}, false
	case r.peek("$(("):
		at := r.pos
		r.pos += 3
		r.arithmetic()
		return part{kind: literal, text: r.src[at:min(r.pos, len(r.src))], quoted: true}, !r.bad
	case r.peek("$("):
		r.pos += 2
		return part{kind: substitution, text: r.balanced(), quoted: quoted}, !r.bad
	case r.peek("${"):
		depth, i := 0, r.pos+1
		for ; i < len(r.src); i++ {
			if r.src[i] == '{' {
				depth++
			} else if r.src[i] == '}' {
				if depth--; depth == 0 {
					break
				}
			}
		}
		if i == len(r.src) {
			r.bad = true
			return part{}, false
		}
		in := r.src[r.pos+2 : i]
		at := r.pos
		r.pos = i + 1
		if m := varBrace.FindStringSubmatch(in); m != nil {
			if m[2] == "?" { // what it says when there is none
				m[3] = ""
			}
			return part{kind: variable, text: m[1], or: m[3], quoted: quoted && !strings.HasPrefix(in, "=")}, true
		}
		return part{kind: literal, text: r.src[at:r.pos], quoted: true}, true
	}
	if m := varName.FindStringSubmatch(r.src[r.pos:]); m != nil {
		r.pos += len(m[0])
		return part{kind: variable, text: m[1], quoted: quoted}, true
	}
	return part{}, false
}

// balanced reads up to the bracket that closes a substitution, past quotes, comments and heredocs in it.
func (r *reader) balanced() string {
	start := r.pos
	in := &reader{src: r.src, pos: r.pos}
	depth, atWord := 1, true
	for !in.end() && !in.bad {
		c := in.src[in.pos]
		was := atWord
		atWord = false
		switch {
		case c == '\'' || c == '"' || c == '\\' || c == '$' || c == '`':
			at := in.pos
			in.word()
			if in.pos == at {
				in.pos++
			}
			continue
		case c == '#' && was:
			for !in.end() && in.src[in.pos] != '\n' {
				in.pos++
			}
			atWord = true
			continue
		case in.peek("<<") && !in.peek("<<<"):
			var s simple
			in.redirect(&s)
			continue
		case c == '\n':
			in.pos++
			in.heredocs()
			atWord = true
			continue
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth == 0 {
				r.pos = in.pos + 1
				return r.src[start:in.pos]
			}
		}
		atWord = strings.IndexByte(wordEnds, c) >= 0
		in.pos++
	}
	r.bad = true
	return ""
}

// plain is words[i] when it holds nothing to expand, else "".
func plain(words []word, i int) string {
	if i >= len(words) {
		return ""
	}
	var b strings.Builder
	for _, p := range words[i] {
		if p.kind != literal {
			return ""
		}
		b.WriteString(p.text)
	}
	return b.String()
}
