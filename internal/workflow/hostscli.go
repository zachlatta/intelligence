package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HostsCLIUsage is `intelligence hosts`'s help.
const HostsCLIUsage = `usage: intelligence hosts intermittent <host> on|off
       intelligence hosts bot-turns <host> on|off [--token <id> | --token-file <path>]
       intelligence hosts archive <host>
       intelligence hosts unarchive <host>
       intelligence hosts add-repo <host> <repo> [--dir <path>]
       intelligence hosts verify <host>

intermittent marks <host>, one of this host's account's hosts, as one that comes and goes (on: a
laptop that sleeps or leaves the network) or as an ordinary host (off). An intermittent host gets
new work only while it is available (host_status.available); it comes back by itself when it
reports.

bot-turns says whether bots may run their turns on <host>. A turn carries the bot's private files and chats,
so a new host is off, and none goes to a host that is off, even when no other is up: it waits. Off again,
turns at work there go on to their end and no more start. Only the owner switches it on: signed in to the
account page in their browser, or through an agent approval token that may edit bots (bot_edit, scope all; see
intelligence agent-token), which this uses from --token <id>, --token-file <path>, INTELLIGENCE_AGENT_TOKEN or
the only one saved here. This host's key only switches it off, which needs no token.

archive puts away <host>, an old host: it keeps its key and everything it reported, but leaves
Host monitoring, the machines page and the host pickers and takes no new work, even if it reports
again (host_status.archived). A host with active runs is not archived. unarchive brings it back.

add-repo adds <repo> (owner/name, GitHub URL, or owner/name:/path) to an active burst devbox and
queues cloning and Paseo project registration immediately. Pass --dir <path> when the checkout path
differs from ~/dev/<owner>/<name>.

verify requests an immediate end-to-end readiness re-check on a burst devbox.

It reaches the server with this host's key (HOST_SERVER and the key, as the host client has them),
so it runs on any enrolled host, unattended; only bot-turns on needs a token as well.
`

// HostsCLI is `intelligence hosts`: account settings of the account's hosts, set with this host's
// key (POST /api/hosts/{host}/intermittent, /bot-turns, /archived, and /api/devboxes/{host}/repos, /verify), or with an
// agent approval token (hostsBotTurnsCLI).
func HostsCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, HostsCLIUsage)
		return 2
	}
	if len(args) >= 1 && (args[0] == "add-repo" || args[0] == "verify") {
		return hostsDevboxCLI(ctx, args, getenv, stdout, stderr, client, usage)
	}
	if len(args) >= 1 && args[0] == "bot-turns" {
		c := agentTokenClient{ctx: ctx, getenv: getenv, stdout: stdout, stderr: stderr, client: client, sleep: time.Sleep}
		return hostsBotTurnsCLI(c, args[1:], usage)
	}
	var host, setting, done string
	var on bool
	switch {
	case len(args) == 3 && args[0] == "intermittent":
		host, setting = args[1], "intermittent"
		switch state := args[2]; state {
		case "on", "true", "yes":
			on = true
			done = host + " comes and goes: it gets new work only while it is available"
		case "off", "false", "no":
			done = host + " is an ordinary host"
		default:
			return usage(fmt.Errorf("%q: want on or off", state))
		}
	case len(args) == 2 && args[0] == "archive":
		host, setting, on = args[1], "archived", true
		done = host + " is archived: it is left out of Host monitoring and takes no new work"
	case len(args) == 2 && args[0] == "unarchive":
		host, setting = args[1], "archived"
		done = host + " is no longer archived"
	default:
		return usage(errors.New("want: intermittent <host> on|off, bot-turns <host> on|off, archive <host>, unarchive <host>, add-repo <host> <repo> [--dir <path>] or verify <host>"))
	}
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	body, _ := json.Marshal(map[string]bool{setting: on})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(server, "/")+"/api/hosts/"+url.PathEscape(host)+"/"+setting, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	res, err := HostClient(getenv, client).Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer res.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	if res.StatusCode != http.StatusNoContent {
		fmt.Fprintf(stderr, "%s: %s\n", res.Status, strings.TrimSpace(string(msg)))
		return 1
	}
	fmt.Fprintln(stdout, done)
	return 0
}

// hostsBotTurnsCLI is `intelligence hosts bot-turns`. On goes with an agent approval token; off with this host's key, or a
// token that is named.
func hostsBotTurnsCLI(c agentTokenClient, args []string, usage func(error) int) int {
	var rest []string
	var file, id string
	for i := 0; i < len(args); i++ {
		name, value, given := strings.Cut(args[i], "=")
		var to *string
		switch name {
		case "--token":
			to = &id
		case "--token-file":
			to = &file
		default:
			if strings.HasPrefix(args[i], "-") {
				return usage(fmt.Errorf("unexpected argument %q", args[i]))
			}
			rest = append(rest, args[i])
			continue
		}
		if !given && i+1 < len(args) {
			i++
			value = args[i]
		}
		if value == "" {
			return usage(fmt.Errorf("%s needs a value", name))
		}
		*to = value
	}
	if len(rest) != 2 {
		return usage(errors.New("want: bot-turns <host> on|off"))
	}
	host, on := rest[0], false
	done := "no bot turn starts on " + host + " any more"
	switch state := rest[1]; state {
	case "on", "true", "yes":
		on, done = true, "bots may run on "+host
	case "off", "false", "no":
	default:
		return usage(fmt.Errorf("%q: want on or off", state))
	}
	auth := "" // this host's key
	if on || file != "" || id != "" {
		token, _, err := c.token(file, id)
		if err != nil {
			fmt.Fprintf(c.stderr, "a host key does not turn bot turns on: that takes the owner's signed-in browser (the account page) or an agent approval token that may edit bots (bot_edit): %v\n", err)
			return 1
		}
		auth = token
	}
	a := c.do(http.MethodPost, "/api/hosts/"+url.PathEscape(host)+"/bot-turns", auth, map[string]bool{"allowed": on})
	if a.err != nil {
		fmt.Fprintln(c.stderr, a.err)
		return 1
	}
	if a.status != http.StatusNoContent {
		fmt.Fprintf(c.stderr, "%d %s: %s\n", a.status, http.StatusText(a.status), a.message())
		return 1
	}
	fmt.Fprintln(c.stdout, done)
	return 0
}

func hostsDevboxCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client, usage func(error) int) int {
	var host, pathSuffix string
	var payload any
	switch args[0] {
	case "add-repo":
		if len(args) < 3 {
			return usage(errors.New("add-repo needs <host> <repo> [--dir <path>]"))
		}
		host = args[1]
		repo := args[2]
		dir := ""
		for i := 3; i < len(args); i++ {
			switch {
			case args[i] == "--dir" && i+1 < len(args):
				i++
				dir = args[i]
			case strings.HasPrefix(args[i], "--dir="):
				dir = strings.TrimPrefix(args[i], "--dir=")
			default:
				return usage(fmt.Errorf("unexpected argument %q", args[i]))
			}
		}
		pathSuffix = "/repos"
		payload = map[string]string{"repo": repo, "directory": dir}
	case "verify":
		if len(args) != 2 {
			return usage(errors.New("verify needs <host>"))
		}
		host = args[1]
		pathSuffix = "/verify"
		payload = map[string]any{}
	}
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(server, "/")+"/api/devboxes/"+url.PathEscape(host)+pathSuffix, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	res, err := HostClient(getenv, client).Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer res.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		fmt.Fprintf(stderr, "%s: %s\n", res.Status, strings.TrimSpace(string(msg)))
		return 1
	}
	fmt.Fprintln(stdout, strings.TrimSpace(string(msg)))
	return 0
}
