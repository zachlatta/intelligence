package hostclient

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Claude Code saves a tool result too large for the conversation under
// <config dir>/projects/<project slug>/<session id>/tool-results/ and tells the agent to read it
// there. That read can still raise a prompt in bypassPermissions (a piped shell command does), and
// an unattended agent's prompts are denied, so the agent lost its own output. OwnToolResultRead
// recognises exactly that read; the permission watchdog allows it and denies everything else.

var (
	claudeSlugUnsafe = regexp.MustCompile(`[^a-zA-Z0-9]`)
	claudeSessionID  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
)

// claudeProjectSlug is Claude Code's directory name for a project at cwd: every character other
// than an ASCII letter or digit becomes '-'. Claude shortens and hashes a name over 200
// characters; those are not recognised (their reads stay denied).
func claudeProjectSlug(cwd string) string {
	slug := claudeSlugUnsafe.ReplaceAllString(cwd, "-")
	if len(slug) > 200 {
		return ""
	}
	return slug
}

// ownToolResultsDir is where Claude Code keeps the persisted tool output of agent a, or "".
func ownToolResultsDir(claudeDir string, a paseo.Agent) string {
	slug, session := claudeProjectSlug(a.Cwd), a.SessionID()
	if claudeDir == "" || !filepath.IsAbs(claudeDir) || !filepath.IsAbs(a.Cwd) || slug == "" || !claudeSessionID.MatchString(session) {
		return ""
	}
	return filepath.Join(claudeDir, "projects", slug, session, "tool-results")
}

// OwnToolResultRead reports whether request only reads files in agent a's own tool-results
// directory under claudeDir: a Read of one of them, or a shell command of read-only filters
// (toolResultShellReads) whose files are all there. Paths must be absolute, exist, and stay inside
// the directory once links are resolved.
func OwnToolResultRead(claudeDir string, a paseo.Agent, request paseo.Permission) bool {
	if a.Provider != "claude" {
		return false
	}
	dir := ownToolResultsDir(claudeDir, a)
	if dir == "" {
		return false
	}
	switch request.Name {
	case "Read":
		return insideToolResults(dir, request.Input.FilePath)
	case "Bash":
		paths, ok := toolResultShellReads(request.Input.Command)
		if !ok || len(paths) == 0 {
			return false
		}
		for _, p := range paths {
			if !insideToolResults(dir, p) {
				return false
			}
		}
		return true
	}
	return false
}

// insideToolResults reports whether path names an existing file strictly inside dir, before and
// after resolving links.
func insideToolResults(dir, path string) bool {
	if !filepath.IsAbs(path) || !within(dir, filepath.Clean(path)) {
		return false
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || !within(realDir, real) {
		return false
	}
	info, err := os.Stat(real)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// within reports whether path is strictly below dir (both clean).
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// shellReaders are the filters a tool-results read may pipe through. Each reads its file
// arguments and writes only to standard output. For grep and jq the first operand is a pattern
// or a filter, not a file.
var shellReaders = map[string]bool{"cat": true, "head": true, "tail": true, "wc": true, "grep": true, "jq": true}

// shellOption is an option that takes no file: a flag cluster, maybe with a number glued on
// (-c2000), or a long flag, maybe with a number (--lines=20). shellNumber is a count.
var (
	shellOption = regexp.MustCompile(`^(-[a-zA-Z]+[0-9]*|--[a-z][a-z-]*(=[0-9]+)?)$`)
	shellNumber = regexp.MustCompile(`^[+-]?[0-9]+$`)
)

// countOptions take the count that follows them, per command.
var countOptions = map[string]map[string]bool{
	"head": {"-n": true, "-c": true}, "tail": {"-n": true, "-c": true},
	"grep": {"-m": true, "-A": true, "-B": true, "-C": true},
}

// refusedOptions read another file, recurse, or take arguments this parser does not follow:
// grep's pattern files and directory walks. refusedShort are the same as letters in a short
// cluster (-rn). jq has an allowlist instead (jqFlags).
var (
	refusedOptions = map[string]map[string]bool{
		"grep": {"--file": true, "--recursive": true, "--dereference-recursive": true, "--directories": true,
			"--include": true, "--exclude": true, "--exclude-from": true, "--exclude-dir": true, "--regexp": true},
	}
	refusedShort = map[string]string{"grep": "frRd"}
)

// jq takes only these flags, all read-only, and short clusters of jqShortFlags (-rc). Every other
// option is refused, known or not: some load files or run code (--run-tests runs its file as jq
// programs, -L and --rawfile read other files).
var (
	jqFlags = map[string]bool{"-0": true, "--raw-output": true, "--compact-output": true, "--exit-status": true,
		"--sort-keys": true, "--ascii-output": true, "--monochrome-output": true, "--null-input": true, "--slurp": true,
		"--raw-input": true, "--tab": true, "--join-output": true, "--raw-output0": true, "--unbuffered": true}
	jqShortFlags = regexp.MustCompile(`^-[rceSaMnsRj]+$`)
)

// jqModuleWords are the jq filter words that load modules or data from a search path, which a
// filter can point at any directory ({search: "/etc"}).
var jqModuleWords = []string{"import", "include", "modulemeta"}

// jqLoadsModules reports whether a jq filter may use the module system; any appearance of a
// module word, even in a string, counts.
func jqLoadsModules(filter string) bool {
	for _, word := range jqModuleWords {
		if strings.Contains(filter, word) {
			return true
		}
	}
	return false
}

// toolResultShellReads parses command as a pipeline of shellReaders and returns the files it
// reads, or false if it does anything else: another command, a list, a redirection, a
// substitution, an expansion, a glob, an option that names a file, or a file operand after the
// first stage (a later stage reads only its input).
func toolResultShellReads(command string) ([]string, bool) {
	stages, ok := shellPipeline(command)
	if !ok {
		return nil, false
	}
	var files []string
	for i, words := range stages {
		name := words[0]
		if !shellReaders[name] {
			return nil, false
		}
		program := name == "grep" || name == "jq" // the first operand is a pattern or a filter
		for j := 1; j < len(words); j++ {
			w := words[j]
			if name == "jq" && strings.HasPrefix(w, "-") && len(w) > 1 {
				if !jqFlags[w] && !jqShortFlags.MatchString(w) {
					return nil, false
				}
				continue
			}
			if strings.HasPrefix(w, "-") && len(w) > 1 {
				long, _, _ := strings.Cut(w, "=")
				short := !strings.HasPrefix(w, "--")
				if !shellOption.MatchString(w) || refusedOptions[name][long] || short && strings.ContainsAny(w[1:], refusedShort[name]) {
					return nil, false
				}
				if countOptions[name][w] && j+1 < len(words) && shellNumber.MatchString(words[j+1]) {
					j++
				}
				if name == "grep" && w == "-e" && j+1 < len(words) {
					j++ // the pattern
					program = false
				}
				continue
			}
			if program {
				if name == "jq" && jqLoadsModules(w) {
					return nil, false
				}
				program = false
				continue
			}
			if i > 0 {
				return nil, false
			}
			files = append(files, w)
		}
	}
	return files, true
}

// shellPipeline splits command into the words of each stage of a pipeline, handling single and
// double quotes. It refuses anything the shell would treat as more than words and pipes: list and
// redirection operators, substitutions and expansions (also inside double quotes), escapes,
// globs, comments, home and brace expansion, and newlines.
func shellPipeline(command string) ([][]string, bool) {
	var (
		stages [][]string
		words  []string
		word   strings.Builder
		inWord bool
		quote  rune
	)
	endWord := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	for _, r := range command {
		switch {
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '$', '`', '\\', '!':
				return nil, false
			default:
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			endWord()
		case r == '|':
			endWord()
			if len(words) == 0 {
				return nil, false // || or a leading pipe
			}
			stages = append(stages, words)
			words = nil
		case strings.ContainsRune(";&<>()$`\\*?[]{}~#!\n\r", r):
			return nil, false
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	endWord()
	if quote != 0 || len(words) == 0 {
		return nil, false
	}
	return append(stages, words), true
}
