package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// mentionStartRe is a text that starts with a mention: @ or @_ and a word a slug could be (bot.go's slugRe,
// in any case), then white space, or punctuation with white space or the end after it. A slash is a path's.
var mentionStartRe = regexp.MustCompile(`^@_?[A-Za-z0-9][A-Za-z0-9-]{0,47}(?:[\s\p{Z}]|[^\P{P}/\\]+(?:[\s\p{Z}]|$))`)

// postTextFlag is readTextFlag for the --text of what a bot posts, which often starts with a mention: when
// no file has the whole rest of raw as its name, such a text is sent as it is, however long. The server
// knows whom it names.
func postTextFlag(raw string, stdin io.Reader, stdinUsed *bool) (string, error) {
	if path, ok := strings.CutPrefix(raw, "@"); ok {
		// any error will do: a long message is no "not found" but "file name too long"
		if st, err := os.Stat(path); (err != nil || st.IsDir()) && mentionStartRe.MatchString(strings.TrimSpace(raw)) {
			return raw, nil
		}
	}
	text, err := readTextFlag("--text", raw, stdin, stdinUsed)
	var unread *fs.PathError
	if errors.As(err, &unread) {
		err = fmt.Errorf("%w; to post text that starts with @, use --text - and standard input", err)
	}
	return text, err
}

// commsRef is s (kind:id, or page:<slug>/pages/<file>.md) as the server takes a reference.
func commsRef(s string) (map[string]string, error) {
	kind, id, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || id == "" {
		return nil, fmt.Errorf("--ref %q: want owner_message:<id>, run:<id>, proposal:<id> or page:<slug>/pages/<file>.md", s)
	}
	if kind != "page" {
		return map[string]string{"kind": kind, "id": id}, nil
	}
	bot, path, ok := strings.Cut(id, "/")
	if !ok {
		return nil, fmt.Errorf("--ref %q: want page:<slug>/pages/<file>.md", s)
	}
	return map[string]string{"kind": kind, "bot": strings.TrimPrefix(bot, "@"), "path": path}, nil
}

// proposedPostArgs is the payload of `intelligence bot propose post`.
func proposedPostArgs(text, channel, topic, topicID, owner string, refs []string) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("propose post needs --text <text>|@<file>|-")
	}
	if (topicID == "") == (channel == "" || topic == "") {
		return nil, errors.New("propose post needs --channel and --topic, to start a topic, or --topic-id, to reply in one")
	}
	post := map[string]any{"text": text}
	for name, v := range map[string]string{"channel": strings.TrimPrefix(channel, "#"), "topic": topic, "topicId": topicID, "owner": owner} {
		if v != "" {
			post[name] = v
		}
	}
	list := make([]map[string]string, 0, len(refs))
	for _, r := range refs {
		ref, err := commsRef(r)
		if err != nil {
			return nil, err
		}
		list = append(list, ref)
	}
	if len(list) > 0 {
		post["refs"] = list
	}
	return post, nil
}

// refsFlag is --ref, repeatable. A path may hold a comma, so it is not a listFlag.
type refsFlag []string

func (f *refsFlag) String() string     { return strings.Join(*f, " ") }
func (f *refsFlag) Set(v string) error { *f = append(*f, v); return nil }

// lastOf is a repeatable flag for a command that takes it once: "" when it is not given.
func lastOf(given []string) string {
	if len(given) == 0 {
		return ""
	}
	return given[len(given)-1]
}

// questionFlag is --question: the id of the message that asks, 0 when it is not given.
func questionFlag(s string) (int64, error) {
	if s = strings.TrimPrefix(strings.TrimSpace(s), "m"); s == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("--question is the id of the message that asks: a number")
	}
	return id, nil
}

// botCommsCLI is `intelligence bot comms ...` and `intelligence bot page read`: Channels, for the
// bot whose turn this is.
func botCommsCLI(c agentTokenClient, cmd string, args []string, inContainer bool, stdin io.Reader, usage func(error) int) int {
	if len(args) == 0 {
		return usage(fmt.Errorf("%s: want a command", cmd))
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("intelligence bot "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	turn := fs.String("turn", "", "")
	channel, status, topic := fs.String("channel", "", ""), fs.String("status", "", ""), fs.String("topic", "", "")
	text, owner, decision := fs.String("text", "", ""), fs.String("owner", "", ""), fs.String("decision", "", "")
	why, question := fs.String("why", "", ""), fs.String("question", "", "")
	escalate, remove, isNew := fs.Bool("escalate", false, ""), fs.Bool("remove", false, ""), fs.Bool("new", false, "")
	decisionKind, check := fs.String("kind", "", ""), fs.String("check", "", "")
	var refs refsFlag
	fs.Var(&refs, "ref", "")
	pos, err := botFlags(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(c.stdout, BotCLIUsage)
		return 0
	}
	if err != nil {
		return usage(err)
	}
	id := strings.TrimSpace(*turn)
	if id == "" {
		id = currentBotTurn(c.getenv)
	}
	if !uuidRe.MatchString(strings.ToLower(id)) {
		return usage(errors.New("--turn is the turn's id"))
	}
	base := "/api/bot-turns/" + id
	if inContainer {
		base = "/v2/bot-turns/" + id // the agent socket's route for the turn
	}
	post := func(path string, body any) int {
		return c.printJSON(c.do(http.MethodPost, base+path, "", body))
	}
	stdinUsed := false
	if cmd == "page" {
		if sub != "read" || len(pos) != 2 {
			return usage(errors.New("page: want read <slug> <pages/file.md>"))
		}
		a := c.do(http.MethodPost, base+"/peer-page", "", map[string]string{"bot": strings.TrimPrefix(pos[0], "@"), "path": pos[1]})
		var p struct {
			Bot, Path, Content, Notice string
		}
		if a.err != nil || a.status != http.StatusOK || json.Unmarshal(a.body, &p) != nil {
			return c.printJSON(a)
		}
		fmt.Fprintf(c.stdout, "[%s of @%s. %s]\n\n%s\n[end of %s of @%s]\n", p.Path, p.Bot, p.Notice, strings.TrimSuffix(p.Content, "\n"), p.Path, p.Bot)
		return 0
	}
	switch sub {
	case "channels":
		return post("/comms/channels", struct{}{})
	case "topics":
		return post("/comms/topics", map[string]string{"channel": strings.TrimPrefix(*channel, "#"), "status": *status})
	case "read":
		if len(pos) != 1 {
			return usage(errors.New("comms read needs the topic's id"))
		}
		return post("/comms/read", map[string]string{"topic": pos[0]})
	case "post":
		body, err := postTextFlag(*text, stdin, &stdinUsed)
		if err != nil || strings.TrimSpace(body) == "" || strings.TrimSpace(*topic) == "" {
			return usage(errors.Join(errors.New("comms post needs --topic <title or id> and --text <text>|@<file>|-"), err))
		}
		list := []map[string]string{}
		for _, r := range refs {
			ref, err := commsRef(r)
			if err != nil {
				return usage(err)
			}
			list = append(list, ref)
		}
		req := map[string]any{"channel": strings.TrimPrefix(*channel, "#"), "topic": *topic, "text": body, "refs": list,
			"escalate": *escalate, "owner": strings.TrimPrefix(*owner, "@"), "new": *isNew, "kind": *decisionKind}
		if *check != "" {
			req["check"] = *check
		}
		a := c.do(http.MethodPost, base+"/comms/post", "", req)
		code := c.printJSON(a)
		var posted struct {
			Notice string `json:"notice"`
		}
		if code == 0 && json.Unmarshal(a.body, &posted) == nil && posted.Notice != "" {
			fmt.Fprintln(c.stderr, posted.Notice) // whom it did not wake, where it is not missed
		}
		return code
	case "react":
		if len(pos) != 2 {
			return usage(errors.New("comms react needs the message's id and an emoji"))
		}
		msg, err := strconv.ParseInt(strings.TrimPrefix(pos[0], "m"), 10, 64)
		if err != nil {
			return usage(errors.New("comms react needs the message's id: a number"))
		}
		return post("/comms/react", map[string]any{"message": msg, "emoji": pos[1], "remove": *remove})
	case "resolve":
		if len(pos) != 1 {
			return usage(errors.New("comms resolve needs the topic's id"))
		}
		d, err := readTextFlag("--decision", *decision, stdin, &stdinUsed)
		if err != nil {
			return usage(err)
		}
		return post("/comms/resolve", map[string]string{"topic": pos[0], "decision": d})
	case "withdraw":
		reason, err := readTextFlag("--why", *why, stdin, &stdinUsed)
		msg, qerr := questionFlag(*question)
		if err = errors.Join(err, qerr); err != nil || len(pos) != 1 || strings.TrimSpace(reason) == "" {
			return usage(errors.Join(errors.New("comms withdraw needs the topic's id and --why <text>|@<file>|-"), err))
		}
		return post("/comms/withdraw", map[string]any{"topic": pos[0], "why": reason, "question": msg})
	case "settle":
		msg, err := questionFlag(*question)
		if err != nil || len(pos) != 1 || len(refs) != 1 {
			return usage(errors.Join(errors.New("comms settle needs the topic's id and one --ref owner_message:<id>"), err))
		}
		ref, err := commsRef(refs[0])
		if err != nil {
			return usage(err)
		}
		return post("/comms/settle", map[string]any{"topic": pos[0], "ref": ref, "question": msg})
	case "turns":
		if len(pos) != 1 {
			return usage(errors.New("comms turns needs the topic's id"))
		}
		return post("/comms/turns", map[string]string{"topic": pos[0]})
	}
	return usage(fmt.Errorf("comms %q: want channels, topics, read, post, react, resolve, withdraw, settle or turns", sub))
}
