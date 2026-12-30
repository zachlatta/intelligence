// Package botguard is the reminder that a bot's own turn changes no outside system by hand (docs/bots.md): it reads a shell command
// that the turn's agent is about to run and says, in one sentence, what to use instead. It is no wall. It never runs anything, and
// what it cannot read or is not sure of, it lets run: a wrong refusal costs more than a missed one.
package botguard

import (
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Kind is what a refused command would have changed.
type Kind string

const (
	None       Kind = ""
	CIRetry    Kind = "ci_retry"
	Workflow   Kind = "workflow_start"
	GitHub     Kind = "github"
	Service    Kind = "service"
	Container  Kind = "container"
	Production Kind = "production"
	Database   Kind = "database"
	Phone      Kind = "phone"
)

// Kinds are all of them, in the order they are reported.
var Kinds = []Kind{CIRetry, Workflow, GitHub, Service, Container, Production, Database, Phone}

// UrgentEnv lets a command run whatever it changes: urgent safety is never held up. Its value says why, for whoever reads the turn.
const UrgentEnv = "URGENT_SAFETY"

const urgent = " (only to stop harm that cannot wait, put " + UrgentEnv + "='<why>' before the command)"

// Refusal is the sentence for k: what a turn does not do, and what to use.
func (k Kind) Refusal() string {
	switch k {
	case None:
		return ""
	case CIRetry:
		return "a bot turn never reruns a GitHub job by hand: use the fixed action ci_retry instead (intelligence bot runs action)"
	case Workflow:
		return "a bot turn never starts a GitHub workflow by hand: use the fixed action workflow_start instead (intelligence bot runs action)"
	case GitHub:
		return "a bot turn never changes GitHub by hand: use a Factory Task instead" + urgent
	case Service:
		return "a bot turn never changes a service or a timer by hand: use a Factory Task instead" + urgent
	case Container:
		return "a bot turn never changes a running container by hand: use a Factory Task instead" + urgent
	case Production:
		return "a bot turn never changes a deployment or a production setting by hand: use a Factory Task instead, or coolify-sql to read" + urgent
	case Database:
		return "a bot turn never writes to a production database by hand: use a Factory Task instead" + urgent
	case Phone:
		return "a bot turn never installs a phone app by hand: use its install script, which checks for the owner's yes, or a Factory Task" + urgent
	}
	return ""
}

// Check says what script, as an agent's shell is given it, would change that a bot's turn may not: None to let it run.
func Check(script string) Kind {
	if !mayMatter.MatchString(script) {
		return None
	}
	cmds, ok := parse(script)
	if !ok {
		return None
	}
	w := &walker{script: script, vars: map[string]string{}, funcs: map[string][]simple{}, files: map[string]string{}, from: map[string]bool{}, unsure: map[string]bool{}}
	w.run(cmds, nil, place{}, 0)
	for _, f := range w.found {
		if len(f.targets) > 0 && !slices.ContainsFunc(f.targets, func(t string) bool { return !w.owns(t) }) {
			continue
		}
		return f.kind
	}
	return None
}

// mayMatter is in every script that Check can refuse, so that all others cost nothing. A quote or a backslash can stand in a
// program's name, but only of somebody who wants to get by.
var mayMatter = regexp.MustCompile(`\bgh\b|systemctl|launchctl|systemd-run|crontab|docker|podman|coolify-tinker|coolify-sql|psql|\b(adb|pm)\b`)

type found struct {
	kind    Kind
	targets []string // when all of these are the script's own, it changes nothing outside
}

type place struct {
	remote    bool   // over ssh
	target    string // the host and the container, as named
	container bool
	name      string // the container's
}

type walker struct {
	script string
	vars   map[string]string
	funcs  map[string][]simple
	files  map[string]string // what the script itself wrote with a heredoc
	made   []string          // units and containers that the script itself starts
	found  []found
	steps  int
	read   int // bytes of script and text so far

	// given says that the words "$1" and on are known: in a script, or a function, that is given them. from are the variables made of them.
	given bool
	from  map[string]bool
	// doubt is above 0 in what may not be reached, or not once, and unsure are the variables set there.
	doubt  int
	unsure map[string]bool
}

// owns says whether the script started target itself, or it is plainly there for a test.
func (w *walker) owns(target string) bool {
	return slices.Contains(w.made, strings.TrimSuffix(strings.TrimSuffix(target, ".service"), ".scope")) || strings.Contains(target, "docker run") || strings.Contains(target, "docker create")
}

// maxSteps and maxRead bound the work on one command, however it nests, calls itself or doubles its variables. Past them the rest runs unread.
const maxSteps, maxRead = 20000, 8 << 20

func (w *walker) add(k Kind, targets ...string) { w.found = append(w.found, found{k, targets}) }

// inner walks a script inside the one at hand, with stdin if that is known.
func (w *walker) inner(src string, stdin *string, at place, depth int) {
	if w.read += len(src); depth > maxDepth || w.read > maxRead {
		return
	}
	if cmds, ok := parse(src); ok {
		w.run(cmds, stdin, at, depth)
	}
}

// scriptWith walks a script that is run with args.
func (w *walker) scriptWith(args []string, src string, stdin *string, at place, depth int) {
	had, from, unsure := maps.Clone(w.vars), maps.Clone(w.from), maps.Clone(w.unsure) // what it sets is its own
	w.with(args, func() { w.inner(src, stdin, at, depth) })
	w.vars, w.from, w.unsure = had, from, unsure
}

// with does what with args for the words "$1" and on.
func (w *walker) with(args []string, what func()) {
	had, given := map[string]string{}, w.given
	for _, n := range words {
		if v, ok := w.vars[n]; ok {
			had[n] = v
		}
	}
	w.given = true
	w.give(args)
	what()
	w.given = given
	for _, n := range words {
		if v, ok := had[n]; ok {
			w.vars[n] = v
		} else {
			delete(w.vars, n)
		}
	}
}

// words are the names of the words that a script is given.
var words = strings.Fields("1 2 3 4 5 6 7 8 9 @ * #")

func (w *walker) give(args []string) {
	for i, n := range words[:9] {
		if w.vars[n] = ""; i < len(args) {
			w.vars[n] = args[i]
		}
	}
	w.vars["@"], w.vars["*"], w.vars["#"] = strings.Join(args, " "), strings.Join(args, " "), strconv.Itoa(len(args))
}

// status is how a command ended, as far as its words tell.
type status int

const (
	unknown status = iota // only the run itself knows
	yes
	no
	theirs // it hangs on the words that the script is given, in a way that is not reckoned here
)

type flow int

const (
	onward flow = iota
	returned
	exited
)

// run walks cmds and says how the last one ended. A change counts when it is made, or when it hangs on something that only the run
// itself knows: whoever writes "if it is down, restart it" means to. It does not count where the words given to the script say
// that it is not reached, or where they decide it and this cannot tell how.
func (w *walker) run(cmds []simple, stdin *string, at place, depth int) (status, flow) {
	var piped *string
	last := unknown
	for _, c := range cmds {
		if w.steps++; w.steps > maxSteps || w.read > maxRead || depth > maxDepth {
			return unknown, exited
		}
		if c.defines != "" {
			w.funcs[c.defines] = c.body
			continue
		}
		if c.after == "&&" && (last == no || last == theirs) || c.after == "||" && (last == yes || last == theirs) {
			if last == theirs && w.maybe(c) != onward && w.given {
				return unknown, exited // whether anything follows hangs on them too
			}
			continue
		}
		certain := c.after == "" || last != unknown
		in := stdin
		if piped != nil {
			in = piped
		}
		if c.doc != nil {
			w.substitutions(c.doc.body, at, depth)
			text := w.text(c.doc.body)
			in = &text
		}
		if c.in != nil {
			in = nil
			if text, ok := w.files[w.text(c.in)]; ok {
				in = &text
			}
		}
		for _, x := range c.words {
			w.substitutions(x, at, depth)
		}
		var args []string
		var goes flow
		doubt := w.doubt
		if !certain || c.loop || c.pipeNext || piped != nil {
			w.doubt++
		}
		if c.compound != none {
			last, goes = w.compound(c, in, at, depth)
		} else {
			args = w.fields(c.words)
			w.note(c.words)
			last, goes = w.command(args, in, at, depth)
			if last == unknown {
				last = w.test(args, c.words)
			}
		}
		if c.not && last == yes {
			last = no
		} else if c.not && last == no {
			last = yes
		}
		w.doubt = doubt
		// What ends a script ends what this reads of it, but only where it is sure to be reached.
		if goes != onward && w.given && certain && !c.loop && !c.pipeNext && piped == nil {
			return last, goes
		}
		said := w.says(args, in)
		if c.out != nil && said != nil {
			if f := w.text(c.out); f != "" {
				w.files[f] = *said
			}
		}
		piped = nil
		if c.pipeNext {
			nothing := ""
			if piped = said; piped == nil {
				piped = &nothing
			}
			if len(args) > 1 && program(args[0]) == "tee" && in != nil {
				w.files[args[len(args)-1]] = *in
				piped = in
			}
		}
	}
	return last, onward
}

// compound walks a group, or what is reached of an if or a case.
func (w *walker) compound(c simple, in *string, at place, depth int) (status, flow) {
	switch c.compound {
	case braces:
		return w.run(c.body, in, at, depth+1)
	case subshell:
		w.doubt++ // what it sets is its own
		last, _ := w.run(c.body, in, at, depth+1)
		w.doubt--
		return last, onward
	case condition:
		sure := true
		for _, b := range c.branches {
			is := yes // else
			if b.test != nil {
				if is, _ = w.run(b.test, in, at, depth+1); is == theirs {
					return unknown, w.maybe(c)
				}
			}
			if is == no || !w.given && is == yes && b.test != nil {
				if is == no && w.given {
					continue
				}
				is = unknown // typed, a change under a condition is meant
			}
			if is == unknown || !sure {
				w.doubt++
			}
			last, goes := w.run(b.body, in, at, depth+1)
			if is == unknown || !sure {
				w.doubt--
			}
			if is == yes && sure {
				return last, goes
			}
			if sure = false; is == yes {
				break
			}
		}
	case choice:
		w.substitutions(c.subject, at, depth)
		subject := w.text(c.subject)
		if strings.ContainsAny(subject, "$`") || w.unsureOf([]word{c.subject}) {
			return unknown, w.maybe(c)
		}
		for i, b := range c.branches {
			hit, known := w.matches(subject, b.patterns)
			if !known {
				return unknown, w.maybe(c)
			}
			if !hit {
				continue
			}
			last, goes := w.run(b.body, in, at, depth+1)
			for ; b.falls && goes == onward && i+1 < len(c.branches); i++ {
				b = c.branches[i+1]
				last, goes = w.run(b.body, in, at, depth+1)
			}
			return last, goes
		}
	case none:
	}
	return unknown, onward
}

// maybe is where a list goes on behind c, of which nobody can tell what is reached: nowhere that is sure, when c can end it.
func (w *walker) maybe(c simple) flow {
	w.forget([]simple{c})
	if leaves([]simple{c}) {
		return exited
	}
	return onward
}

// forget takes the variables that cmds set for unsure.
func (w *walker) forget(cmds []simple) {
	for _, c := range cmds {
		for _, x := range c.words {
			if len(x) > 0 && x[0].kind == literal {
				if m := assignment.FindStringSubmatch(x[0].text); m != nil {
					w.unsure[m[1]] = true
				}
			}
		}
		w.forget(c.body)
		for _, b := range c.branches {
			w.forget(b.body)
		}
	}
}

// leaves says whether cmds can end the script or the function that they are in.
func leaves(cmds []simple) bool {
	return slices.ContainsFunc(cmds, func(c simple) bool {
		if name := plain(c.words, 0); name == "exit" || name == "return" || name == "exec" {
			return true
		}
		return c.compound != subshell && c.defines == "" && leaves(c.body) || slices.ContainsFunc(c.branches, func(b branch) bool { return leaves(b.body) })
	})
}

// matches says whether subject is of one of patterns, and whether that can be told.
func (w *walker) matches(subject string, patterns []word) (hit, known bool) {
	for _, p := range patterns {
		var re strings.Builder
		for _, x := range p {
			v := w.value(x)
			if x.kind != literal && strings.ContainsAny(v, "$`") {
				return false, false
			}
			if x.quoted {
				re.WriteString(regexp.QuoteMeta(v))
				continue
			}
			for _, c := range v {
				switch c {
				case '*':
					re.WriteString("(?s:.*)")
				case '?':
					re.WriteString("(?s:.)")
				case '[', ']', '-', '^':
					re.WriteRune(c)
				case '!':
					re.WriteString("^") // in brackets; nobody writes it elsewhere
				default:
					re.WriteString(regexp.QuoteMeta(string(c)))
				}
			}
		}
		m, err := regexp.Compile("^(?:" + re.String() + ")$")
		if err != nil {
			return false, false
		}
		if m.MatchString(subject) {
			return true, true
		}
	}
	return false, true
}

// ofTheirs says whether words hold one that the script is given, or a variable made of one.
func (w *walker) ofTheirs(list []word) bool {
	return w.given && slices.ContainsFunc(list, func(x word) bool {
		return slices.ContainsFunc(x, func(p part) bool {
			return p.kind == variable && (slices.Contains(words, p.text) || w.from[p.text])
		})
	})
}

// unsureOf says whether words hold a variable whose value only the run itself knows.
func (w *walker) unsureOf(list []word) bool {
	return slices.ContainsFunc(list, func(x word) bool {
		return slices.ContainsFunc(x, func(p part) bool { return p.kind == variable && w.unsure[p.text] })
	})
}

// note keeps which variables are made of the words that the script is given.
func (w *walker) note(list []word) {
	for _, x := range list {
		if len(x) == 0 || x[0].kind != literal {
			continue
		}
		if m := assignment.FindStringSubmatch(x[0].text); m != nil {
			w.from[m[1]] = w.from[m[1]] || w.ofTheirs([]word{x})
			w.unsure[m[1]] = w.doubt > 0 || w.unsureOf([]word{x})
		}
	}
}

// test is how [ args ] ends, for what is plain to see, and how true and false do.
func (w *walker) test(args []string, from []word) status {
	is := func(b bool) status {
		if b {
			return yes
		}
		return no
	}
	if len(args) == 0 {
		return unknown
	}
	switch args[0] {
	case "true", ":":
		return yes
	case "false":
		return no
	case "[", "[[", "test":
	default:
		return unknown
	}
	if !w.given || w.unsureOf(from) { // typed, a change behind a test is meant
		return unknown
	}
	open := unknown
	if w.ofTheirs(from) {
		open = theirs
	}
	a := args[1:]
	if args[0] != "test" {
		if len(a) == 0 || a[len(a)-1] != "]" && a[len(a)-1] != "]]" {
			return open
		}
		a = a[:len(a)-1]
	}
	flip := false
	for len(a) > 1 && a[0] == "!" {
		flip, a = !flip, a[1:]
	}
	if slices.ContainsFunc(a, func(s string) bool { return strings.ContainsAny(s, "$`") }) {
		return open
	}
	switch {
	case len(a) == 1:
		return is(a[0] != "" != flip)
	case len(a) == 2 && a[0] == "-n":
		return is(a[1] != "" != flip)
	case len(a) == 2 && a[0] == "-z":
		return is(a[1] == "" != flip)
	case len(a) != 3:
		return open
	}
	if args[0] == "[[" && strings.ContainsAny(a[2], "*?[") { // a pattern
		return open
	}
	x, xerr := strconv.Atoi(a[0])
	y, yerr := strconv.Atoi(a[2])
	switch op := a[1]; {
	case op == "=" || op == "==":
		return is(a[0] == a[2] != flip)
	case op == "!=":
		return is(a[0] != a[2] != flip)
	case xerr != nil || yerr != nil:
		return open
	case op == "-eq":
		return is(x == y != flip)
	case op == "-ne":
		return is(x != y != flip)
	case op == "-lt":
		return is(x < y != flip)
	case op == "-le":
		return is(x <= y != flip)
	case op == "-gt":
		return is(x > y != flip)
	case op == "-ge":
		return is(x >= y != flip)
	}
	return open
}

// says is what a command prints, when that is plain.
func (w *walker) says(args []string, in *string) *string {
	if len(args) == 0 {
		return nil
	}
	switch program(args[0]) {
	case "echo", "printf":
		s := strings.ReplaceAll(strings.Join(args[1:], " "), `\n`, "\n") + "\n"
		return &s
	case "cat":
		if len(args) == 1 || len(args) == 2 && args[1] == "-" {
			return in
		}
		if text, ok := w.files[args[1]]; ok && len(args) == 2 {
			return &text
		}
	}
	return nil
}

// substitutions walks the scripts in x's $(...).
func (w *walker) substitutions(x word, at place, depth int) {
	for _, p := range x {
		if p.kind == substitution {
			w.inner(p.text, nil, at, depth+1)
		}
	}
}

func (w *walker) value(p part) string {
	switch p.kind {
	case variable:
		if v, ok := w.vars[p.text]; ok && (v != "" || p.or == "") {
			return v
		}
		if p.or != "" {
			return p.or
		}
		return "$" + p.text
	case substitution:
		return "$(" + p.text + ")"
	case literal:
	}
	return p.text
}

func (w *walker) text(x word) string {
	var b strings.Builder
	for _, p := range x {
		v := w.value(p)
		if w.read += len(v); w.read > maxRead {
			break
		}
		b.WriteString(v)
	}
	return b.String()
}

// fields are the arguments that words give. An unquoted variable of plain words gives each, as "docker compose" does.
func (w *walker) fields(words []word) []string {
	var out []string
	for _, x := range words {
		if len(x) == 1 && x[0].kind == variable && (!x[0].quoted || x[0].text == "@") {
			v := w.value(x[0])
			if !strings.Contains(v, "$(") {
				out = append(out, strings.Fields(v)...)
				continue
			}
		}
		out = append(out, w.text(x))
	}
	return out
}

func program(arg string) string { return path.Base(arg) }

var assignment = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\+?=`)

// command walks one command with its arguments.
func (w *walker) command(args []string, in *string, at place, depth int) (last status, goes flow) {
	if depth > maxDepth {
		return
	}
	// NAME=value in front. Alone it sets the variable, for what follows.
	set := map[string]string{}
	for len(args) > 0 {
		m := assignment.FindStringSubmatch(args[0])
		if m == nil {
			break
		}
		set[m[1]] = args[0][len(m[0]):]
		args = args[1:]
	}
	if len(args) == 0 {
		for k, v := range set {
			w.vars[k] = v
		}
		return
	}
	if set[UrgentEnv] != "" || w.vars[UrgentEnv] != "" {
		return
	}
	name, rest := program(args[0]), args[1:]
	again := func(args []string) { last, goes = w.command(args, in, at, depth+1) }
	if body, ok := w.funcs[args[0]]; ok {
		w.with(rest, func() { last, goes = w.run(body, in, at, depth+1) })
		if goes == returned {
			goes = onward
		}
		return last, goes
	}
	switch name {
	case "exit":
		return unknown, exited
	case "return":
		return unknown, returned
	case "read", "for", "select", "getopts": // each sets variables
		for _, a := range rest {
			delete(w.vars, a)
			w.unsure[a] = true
		}
	case "set":
		if i := slices.Index(rest, "--"); i >= 0 && w.given {
			w.give(rest[i+1:])
		}
	case "shift":
		if w.given {
			left, n := strings.Fields(w.vars["@"]), 1
			if len(rest) > 0 {
				n, _ = strconv.Atoi(rest[0])
			}
			w.give(left[min(max(n, 0), len(left)):])
		}
	case "export", "declare", "local", "readonly", "typeset":
		for _, a := range rest {
			if m := assignment.FindStringSubmatch(a); m != nil {
				w.vars[m[1]] = a[len(m[0]):]
			}
		}
	case "eval":
		w.inner(strings.Join(rest, " "), in, at, depth+1)
	case "trap":
		if len(rest) > 1 {
			w.inner(rest[0], nil, at, depth+1)
		}
	case "sh", "bash", "zsh", "dash", "ksh":
		w.shell(rest, in, at, depth)
	case "su":
		if i := slices.Index(rest, "-c"); i >= 0 && i+1 < len(rest) {
			w.inner(rest[i+1], nil, at, depth+1)
		}
	case "ssh", "autossh", "mosh":
		w.ssh(rest, in, depth)
	case "launchctl":
		if len(rest) > 2 && rest[0] == "asuser" { // asuser <uid> <command>
			again(rest[2:])
			return last, goes
		}
		w.launchctl(rest)
	case "systemd-run":
		w.systemdRun(rest, again)
	case "systemctl":
		w.systemctl(rest)
	case "crontab":
		if rest = slices.DeleteFunc(slices.Clone(rest), func(a string) bool { return a == "-i" }); !slices.Contains(rest, "-l") && !helps(rest) {
			w.add(Service)
		}
	case "docker", "podman":
		w.docker(rest, in, at, depth)
	case "docker-compose", "podman-compose":
		w.compose(rest)
	case "gh":
		w.gh(rest, in)
	case "coolify-tinker":
		if len(rest) > 0 && !helps(rest) && !slices.Contains(rest, "--dry-run") && rest[0] != "help" {
			w.add(Production)
		}
	case "coolify-sql":
		if slices.Contains(rest, "--write") {
			w.add(Production)
		}
	case "psql":
		w.psql(rest, in, at, set)
	case "pm":
		if len(rest) > 0 && (rest[0] == "install" || rest[0] == "uninstall") {
			w.phone()
		}
	case "adb":
		w.adb(rest, in, at, depth)
	default:
		if inner, ok := unwrap(name, rest); ok {
			again(inner)
			return last, goes
		}
		w.helper(args[0], in)
		// A runner of the owner's own, such as ~/bin/heavy -p 2 <command>: only by its path, and only when the command stands right behind it.
		if strings.Contains(args[0], "/") {
			i := 0
			for i < len(rest) && (strings.HasPrefix(rest[i], "-") || isDigits(rest[i])) {
				i++
			}
			if i < len(rest) && guarded[program(rest[i])] {
				again(rest[i:])
			}
		}
	}
	return last, goes
}

var guarded = map[string]bool{"gh": true, "systemctl": true, "launchctl": true, "docker": true, "coolify-tinker": true, "psql": true, "ssh": true, "bash": true, "sh": true, "systemd-run": true, "sudo": true, "timeout": true}

func helps(args []string) bool {
	return slices.Contains(args, "--help") || slices.Contains(args, "-h") || slices.Contains(args, "--version")
}

// flags says which of a program's options take the next argument as their value.
type flags struct {
	values     string // of one letter
	long       []string
	positional int // arguments of its own before the command that it runs
}

// skip goes past args' options, and returns those and what is left.
func (f flags) skip(args []string) (opts, rest []string) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return args[:i], args[i+1:]
		}
		if len(a) < 2 || a[0] != '-' {
			break
		}
		i++
		if strings.HasPrefix(a, "--") {
			if slices.Contains(f.long, a) {
				i++
			}
		} else if at := strings.IndexAny(a[1:], f.values); f.values != "" && at >= 0 && at == len(a)-2 {
			i++ // -abc <value of c>; in -c5 the value is there
		}
	}
	i = min(i, len(args))
	return args[:i], args[i:]
}

// wrappers run the command in their arguments.
var wrappers = map[string]flags{
	"sudo": {values: "ughpCTUDRrt", long: []string{"--user", "--group", "--host", "--prompt", "--chdir"}}, "doas": {values: "uC"},
	"env": {values: "uSC", long: []string{"--unset", "--chdir"}}, "timeout": {values: "ks", long: []string{"--kill-after", "--signal"}, positional: 1}, "gtimeout": {values: "ks", positional: 1},
	"nohup": {}, "time": {values: "fo"}, "nice": {values: "n", long: []string{"--adjustment"}}, "ionice": {values: "cnpPu"}, "setsid": {}, "stdbuf": {values: "ioe"}, "command": {}, "exec": {values: "a"}, "builtin": {},
	"noglob": {}, "caffeinate": {values: "tw"}, "chrt": {values: "TPD", positional: 1}, "taskset": {positional: 1}, "flock": {values: "wEc", long: []string{"--timeout", "--wait"}, positional: 1}, "runuser": {values: "ugG"}, "unbuffer": {},
	"watch": {values: "nq", long: []string{"--interval"}}, "xargs": {values: "ILnPsdaE", long: []string{"--max-args", "--max-procs", "--replace", "--delimiter"}}, "sysadmin-env": {},
}

func unwrap(name string, args []string) ([]string, bool) {
	f, ok := wrappers[name]
	if !ok {
		return nil, false
	}
	opts, rest := f.skip(args)
	if name == "command" && (slices.Contains(opts, "-v") || slices.Contains(opts, "-V")) {
		return nil, true
	}
	if name == "env" { // env -S 'a command'
		for i, o := range opts {
			if o == "-S" && i+1 < len(opts) {
				return append(strings.Fields(opts[i+1]), rest...), true
			}
		}
	}
	if name == "watch" && len(rest) == 1 {
		return []string{"sh", "-c", rest[0]}, true
	}
	if name == "flock" && len(rest) > 2 && rest[1] == "-c" {
		return []string{"sh", "-c", rest[2]}, true
	}
	if len(rest) <= f.positional {
		return nil, true
	}
	return rest[f.positional:], true
}

// shell is sh, bash or zsh with args.
func (w *walker) shell(args []string, in *string, at place, depth int) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' && a[0] != '+' || a == "--" {
			if a == "--" || a == "-" {
				if i++; i == len(args) {
					break
				}
				a = args[i]
			}
			if text, ok := w.files[a]; ok { // a script that this one wrote
				if !helps(args[i+1:]) {
					w.scriptWith(args[i+1:], text, in, at, depth+1)
				}
			} else {
				w.helper(a, in)
			}
			return
		}
		if strings.HasPrefix(a, "--") {
			if a == "--rcfile" || a == "--init-file" {
				i++
			} else if a == "--help" || a == "--version" {
				return
			}
			continue
		}
		if a[0] == '-' && strings.Contains(a, "n") { // it reads the script for its grammar, and runs nothing
			return
		}
		if strings.ContainsAny(a, "oO") {
			if i++; i >= len(args) || a[0] == '-' && args[i] == "noexec" {
				return
			}
		}
		if a[0] == '-' && strings.Contains(a, "c") {
			if i+1 < len(args) {
				w.scriptWith(args[min(i+3, len(args)):], args[i+1], in, at, depth+1)
			}
			return
		}
		if a[0] == '-' && strings.Contains(a, "s") {
			if in != nil && !helps(args[i+1:]) {
				w.scriptWith(args[i+1:], *in, nil, at, depth+1)
			}
			return
		}
	}
	if in != nil {
		w.scriptWith(nil, *in, nil, at, depth+1)
	}
}

// helper is a script that an earlier command made and named for psql, such as app-psql.sh, which is given a write to read.
func (w *walker) helper(file string, in *string) {
	if name := program(file); in != nil && strings.Contains(file, "/") && strings.Contains(name, "psql") && !forTests.MatchString(name) && writesSQL(*in) {
		w.add(Database)
	}
}

func (w *walker) ssh(args []string, in *string, depth int) {
	f := flags{values: "BbcDEeFIiJLlmOoPpQRSWw"}
	_, rest := f.skip(args)
	if len(rest) == 0 {
		return
	}
	at := place{remote: true, target: rest[0]}
	_, rest = f.skip(rest[1:])     // ssh takes options behind the host too
	vars, given := w.vars, w.given // the other shell has none of this one's
	w.vars, w.given = map[string]string{}, false
	if u := vars[UrgentEnv]; u != "" {
		w.vars[UrgentEnv] = u
	}
	if len(rest) > 0 {
		w.inner(strings.Join(rest, " "), in, at, depth+1)
	} else if in != nil {
		w.inner(*in, nil, at, depth+1)
	}
	w.vars, w.given = vars, given
}

var launchctlWrites = set("load unload start stop restart kickstart kill bootstrap bootout enable disable remove submit setenv unsetenv config reboot")

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, x := range strings.Fields(words) {
		m[x] = true
	}
	return m
}

func (w *walker) launchctl(args []string) {
	if len(args) > 0 && launchctlWrites[args[0]] {
		w.add(Service)
	}
}

var systemctlWrites = set("start stop restart reload try-restart reload-or-restart try-reload-or-restart isolate kill clean freeze thaw set-property bind mount-image link enable disable reenable " +
	"preset preset-all mask unmask revert add-wants add-requires edit set-default daemon-reload daemon-reexec set-environment unset-environment import-environment poweroff reboot halt kexec suspend hibernate soft-reboot")

func (w *walker) systemctl(args []string) {
	if helps(args) || slices.Contains(args, "--dry-run") {
		return
	}
	var words []string
	f := flags{values: "HMtpPnosC", long: []string{"--host", "--machine", "--type", "--state", "--property", "--lines", "--output", "--signal", "--job-mode", "--kill-whom", "--root"}}
	for rest := args; len(rest) > 0; {
		if _, rest = f.skip(rest); len(rest) > 0 {
			words, rest = append(words, rest[0]), rest[1:]
		}
	}
	if len(words) > 0 && systemctlWrites[words[0]] {
		w.add(Service, words[1:]...)
	}
}

func (w *walker) systemdRun(args []string, again func([]string)) {
	f := flags{values: "HMpuEtC", long: []string{"--host", "--machine", "--property", "--unit", "--setenv", "--slice", "--description", "--service-type", "--uid", "--gid", "--nice", "--working-directory",
		"--on-calendar", "--on-active", "--on-boot", "--on-startup", "--on-unit-active", "--on-unit-inactive", "--timer-property", "--path-property", "--socket-property", "--background"}}
	opts, rest := f.skip(args)
	if helps(opts) {
		return
	}
	for i, o := range opts {
		if strings.HasPrefix(o, "--on-") || strings.HasPrefix(o, "--timer-property") {
			w.add(Service)
			return
		}
		if v, ok := strings.CutPrefix(o, "--unit="); ok {
			w.made = append(w.made, strings.TrimSuffix(v, ".service"))
		} else if (o == "--unit" || o == "-u") && i+1 < len(opts) {
			w.made = append(w.made, strings.TrimSuffix(opts[i+1], ".service"))
		}
	}
	if len(rest) > 0 {
		again(rest)
	}
}

// forTests is in the name of what is there for a test, whose data and life are nobody's.
var forTests = regexp.MustCompile(`(?i)(^|[^a-z])(tests?|testing|te?mp|scratch|proof|throwaway|sandbox)([^a-z]|$)`)

var (
	dockerFlags   = flags{values: "Hcl", long: []string{"--host", "--context", "--config", "--log-level", "--tlscacert", "--tlscert", "--tlskey"}}
	composeFlags  = flags{values: "fp", long: []string{"--file", "--project-name", "--project-directory", "--profile", "--env-file", "--ansi", "--progress", "--parallel"}}
	execFlags     = flags{values: "euw", long: []string{"--env", "--env-file", "--user", "--workdir", "--detach-keys"}}
	dockerWrites  = set("restart stop start kill rm update pause unpause")
	composeWrites = set("restart stop start kill rm update up down pause unpause")
	swarmWrites   = set("create update scale rm rollback deploy up down leave init join")
	updateFlags   = flags{values: "cmst", long: strings.Fields("--time --timeout --signal --cpus --cpuset-cpus --cpuset-mems --cpu-shares --cpu-period --cpu-quota --memory --memory-swap --memory-reservation --pids-limit --restart --blkio-weight")}
)

func (w *walker) docker(args []string, in *string, at place, depth int) {
	global, rest := dockerFlags.skip(args)
	if len(rest) == 0 || helps(global) {
		return
	}
	verb, rest := rest[0], rest[1:]
	if verb == "container" && len(rest) > 0 {
		verb, rest = rest[0], rest[1:]
	}
	switch {
	case verb == "compose":
		w.compose(rest)
	case (verb == "service" || verb == "stack" || verb == "swarm") && len(rest) > 0 && swarmWrites[rest[0]] && !helps(rest):
		w.add(Container)
	case verb == "run" || verb == "create":
		for i, a := range rest {
			if v, ok := strings.CutPrefix(a, "--name="); ok {
				w.made = append(w.made, v)
			} else if a == "--name" && i+1 < len(rest) {
				w.made = append(w.made, rest[i+1])
			}
		}
	case verb == "exec":
		_, rest = execFlags.skip(rest)
		if len(rest) > 1 {
			at.container, at.name, at.target = true, rest[0], at.target+" "+rest[0]
			vars := w.vars
			w.vars = map[string]string{UrgentEnv: vars[UrgentEnv]}
			w.command(rest[1:], in, at, depth+1)
			w.vars = vars
		}
	case dockerWrites[verb] && !slices.Contains(rest, "--help"):
		var targets []string
		for len(rest) > 0 {
			if _, rest = updateFlags.skip(rest); len(rest) > 0 {
				targets, rest = append(targets, rest[0]), rest[1:]
			}
		}
		if len(targets) > 0 && !slices.ContainsFunc(targets, func(t string) bool { return !forTests.MatchString(t) }) {
			return
		}
		w.add(Container, targets...)
	}
}

func (w *walker) compose(args []string) {
	opts, rest := composeFlags.skip(args)
	if len(rest) == 0 || !composeWrites[rest[0]] || helps(args) || slices.Contains(opts, "--dry-run") || slices.Contains(rest, "--dry-run") || forTests.MatchString(strings.Join(args, " ")) {
		return
	}
	w.add(Container)
}

// ghWrites are the subcommands of gh that change something on GitHub.
var ghWrites = map[string]map[string]bool{
	"pr":         set("create new merge close reopen edit comment review ready lock unlock update-branch revert"),
	"issue":      set("create new close reopen edit comment delete develop lock unlock pin unpin transfer"),
	"release":    set("create new edit delete delete-asset upload"),
	"repo":       set("create new edit delete fork rename sync archive unarchive"),
	"run":        set("cancel delete"),
	"workflow":   set("enable disable"),
	"secret":     set("set delete remove"),
	"variable":   set("set delete remove"),
	"label":      set("create new edit delete clone"),
	"cache":      set("delete"),
	"gist":       set("create new edit delete rename"),
	"ssh-key":    set("add delete"),
	"gpg-key":    set("add delete"),
	"project":    set("create edit delete close copy link unlink mark-template field-create field-delete item-add item-archive item-create item-delete item-edit"),
	"codespace":  set("create delete edit stop rebuild"),
	"agent-task": set("create"),
}

func (w *walker) gh(args []string, in *string) {
	if helps(args) {
		return
	}
	f := flags{values: "R", long: []string{"--repo", "--hostname"}}
	_, rest := f.skip(args)
	if len(rest) == 0 {
		return
	}
	noun := rest[0]
	if noun == "api" {
		w.ghAPI(rest[1:], in)
		return
	}
	_, rest = f.skip(rest[1:])
	if len(rest) == 0 {
		return
	}
	switch verb := rest[0]; {
	case readsOnly(noun, verb, rest[1:]):
	case noun == "run" && verb == "rerun":
		w.add(CIRetry)
	case noun == "workflow" && verb == "run":
		w.add(Workflow)
	case ghWrites[noun][verb]:
		w.add(GitHub)
	case noun == "repo" && verb == "deploy-key" && len(rest) > 1 && rest[1] != "list":
		w.add(GitHub)
	}
}

// readsOnly says whether a subcommand that can change GitHub does not, by the way it is asked.
func readsOnly(noun, verb string, args []string) bool {
	f, ask := flags{}, []string{}
	switch {
	case noun == "issue" && verb == "develop":
		f, ask = flags{values: "bnR", long: []string{"--base", "--branch-repo", "--name", "--repo", "--issue-repo"}}, []string{"-l", "--list", "--list=true"}
	case noun == "pr" && (verb == "create" || verb == "new"):
		f, ask = flags{values: "aBbFHlmprTtR", long: []string{"--assignee", "--base", "--body", "--body-file", "--head", "--label", "--milestone", "--project", "--recover", "--reviewer", "--template", "--title", "--repo"}}, []string{"--dry-run", "--dry-run=true"}
	case noun == "repo" && verb == "sync": // with no repository named, it brings this checkout up to date
		_, rest := flags{values: "bs", long: []string{"--branch", "--source"}}.skip(args)
		return len(rest) == 0
	}
	for i := 0; i < len(args); i++ {
		if slices.Contains(ask, args[i]) {
			return true
		}
		if a := args[i]; slices.Contains(f.long, a) || len(a) == 2 && a[0] == '-' && strings.Contains(f.values, a[1:]) {
			i++ // its value
		}
	}
	return false
}

// githubURL begins the whole address of a GitHub API endpoint, on github.com or on a server of one's own.
var githubURL = regexp.MustCompile(`^https?://[^/]+/(api/graphql$|api/v3/)?`)

var (
	rerunPath    = regexp.MustCompile(`/(rerun|rerun-failed-jobs)$`)
	dispatchPath = regexp.MustCompile(`/actions/workflows/[^/]+/dispatches$`)
	readByPost   = regexp.MustCompile(`^(markdown(/raw)?|search/.*|repos/[^/]+/[^/]+/releases/generate-notes)$`)
	mutation     = regexp.MustCompile(`(?m)(^|[=\s'"])mutation\b\s*[\w({]`)
)

func (w *walker) ghAPI(args []string, in *string) {
	method, sends, endpoint, body := "", false, "", ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		value := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		name, inline, has := strings.Cut(a, "=")
		switch {
		case a == "-X" || a == "--method":
			method = value()
		case strings.HasPrefix(a, "-X"):
			method = strings.TrimPrefix(a[2:], "=")
		case name == "--method" && has:
			method = inline
		case a == "-f" || a == "-F" || a == "--field" || a == "--raw-field":
			sends, body = true, body+"\n"+value()
		case name == "--field" || name == "--raw-field" || strings.HasPrefix(a, "-f") || strings.HasPrefix(a, "-F"):
			sends, body = true, body+"\n"+a
		case a == "--input":
			if v := value(); v == "-" && in != nil {
				body += "\n" + *in
			} else {
				body += "\n" + w.files[v]
			}
			sends = true
		case name == "--input":
			sends = true
		case a == "-H" || a == "--header" || a == "-q" || a == "--jq" || a == "-t" || a == "--template" || a == "-p" || a == "--preview" || a == "--hostname" || a == "--cache":
			value()
		case strings.HasPrefix(a, "-"):
		case endpoint == "":
			endpoint = strings.Trim(a, "/")
		}
	}
	if path, _, _ := strings.Cut(endpoint, "?"); path != "" {
		endpoint = path
	}
	if whole := githubURL.FindString(endpoint); strings.HasSuffix(whole, "graphql") {
		endpoint = "graphql"
	} else {
		endpoint = endpoint[len(whole):]
	}
	if endpoint == "graphql" {
		if mutation.MatchString(body) {
			w.add(GitHub)
		}
		return
	}
	method = strings.ToUpper(method)
	if method == "" && sends {
		method = "POST"
	}
	switch {
	case method != "POST" && method != "PUT" && method != "PATCH" && method != "DELETE":
	case method == "POST" && rerunPath.MatchString(endpoint):
		w.add(CIRetry)
	case method == "POST" && dispatchPath.MatchString(endpoint):
		w.add(Workflow)
	case method == "POST" && readByPost.MatchString(endpoint):
	default:
		w.add(GitHub)
	}
}

func (w *walker) phone() {
	if !strings.Contains(w.script, "emulator") { // a test's own phone
		w.add(Phone)
	}
}

func (w *walker) adb(args []string, in *string, at place, depth int) {
	_, rest := flags{values: "sHPLt"}.skip(args)
	if len(rest) == 0 {
		return
	}
	switch rest[0] {
	case "install", "install-multiple", "install-multi-package", "uninstall":
		w.phone()
	case "shell", "exec-out", "exec-in":
		w.inner(strings.Join(rest[1:], " "), in, at, depth+1)
	}
}
