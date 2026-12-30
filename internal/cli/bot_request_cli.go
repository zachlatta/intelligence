package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// requestOp is `intelligence bot request <op>`. The server checks what a command names, so what is
// here is only how its flags are read. Each command that settles an old request adds itself, from a
// file of its own (bot_request_<op>_cli.go).
type requestOp struct {
	flag        string // the flag it needs beside --id, "" for none
	number      bool   // that flag is a message number
	whyOptional bool
	help        string
}

var requestOps = map[string]requestOp{
	"done": {help: "  request done [--turn <id>] --id <message number> --why <text>|@<file>|-\n      Close a request that this bot carries: it is done. Or, whichever bot carries it, an old one whose end is\n      unknown and that asked for nothing."},
	"drop": {help: "  request drop [--turn <id>] --id <message number> --why <text>|@<file>|-\n      Close one it carries: it will not be done. The owner is shown why."},
}

func addRequestOp(name string, op requestOp) bool {
	requestOps[name] = op
	return true
}

// requestHelp is the help of `intelligence bot request`.
func requestHelp() string {
	lines := []string{"usage: intelligence bot request <command> ..."}
	for _, name := range slices.Sorted(maps.Keys(requestOps)) {
		lines = append(lines, requestOps[name].help)
	}
	lines = append(lines, requestListHelp)
	return strings.Join(lines, "\n")
}

func botRequestCLI(c agentTokenClient, args []string, inContainer bool, stdin io.Reader) int {
	usage := func(err error) int {
		_, _ = fmt.Fprintf(c.stderr, "%v\n\n%s\n", err, requestHelp())
		return 2
	}
	sub, named := "", len(args) > 0 && !strings.HasPrefix(args[0], "-") // the command comes first, or not at all
	if named {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("intelligence bot request", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("file", "", "")
	turn, id, why := fs.String("turn", "", ""), fs.String("id", "", ""), fs.String("why", "", "")
	extra := map[string]*string{}
	for _, op := range requestOps {
		if op.flag != "" && extra[op.flag] == nil {
			extra[op.flag] = fs.String(op.flag, "", "")
		}
	}
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(c.stdout, requestHelp())
		return 0
	}
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("%q is left over: the command comes first, then its flags, and a text of several words goes in quotes", fs.Arg(0))
	}
	if err != nil {
		return usage(err)
	}
	// A flag counts as given also with nothing in it, as from an unset variable: none is passed over.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	path, err := botTurnPath(c.getenv, *turn, "/request", inContainer)
	if err != nil {
		return usage(err)
	}
	stdinUsed := false
	readText := func(name, raw string) (string, error) { return readTextFlag(name, raw, stdin, &stdinUsed) }
	if given["file"] {
		delete(given, "file")
		delete(given, "turn")
		if named || len(given) != 0 {
			return usage(errors.New("--file has all that is said of each request in it: give only --file, and --turn if needed"))
		}
		list, err := readRequestList(*file, readText)
		if err != nil {
			return usage(err)
		}
		return c.requestList(path, list)
	}
	op, ok := requestOps[sub]
	if !ok {
		return usage(fmt.Errorf("request needs one of %s, and flags after it", strings.Join(slices.Sorted(maps.Keys(requestOps)), ", ")))
	}
	n, err := messageNumber("--id", *id)
	if err != nil {
		return usage(err)
	}
	body := map[string]any{"op": sub, "id": n}
	for name, value := range extra {
		switch {
		case name != op.flag && given[name]:
			return usage(fmt.Errorf("request %s does not take --%s", sub, name))
		case name != op.flag:
		case op.number:
			if body[name], err = messageNumber("--"+name, *value); err != nil {
				return usage(err)
			}
		case strings.TrimSpace(*value) == "":
			return usage(fmt.Errorf("request %s needs --%s", sub, name))
		default:
			body[name] = *value
		}
	}
	text, err := readText("--why", *why)
	if err != nil || strings.TrimSpace(text) == "" && (given["why"] || !op.whyOptional) {
		return usage(errors.Join(errors.New("request needs --why <text>|@<file>|-"), err))
	}
	if text != "" {
		body["why"] = text
	}
	return c.printJSON(c.do(http.MethodPost, path, "", body))
}

func messageNumber(name, given string) (int64, error) {
	n, err := strconv.ParseInt(given, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s takes a message number", name)
	}
	return n, nil
}
