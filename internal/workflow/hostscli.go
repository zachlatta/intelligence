package workflow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// HostsCLIUsage is `intelligence hosts`'s help.
const HostsCLIUsage = `usage: intelligence hosts intermittent <host> on|off
       intelligence hosts bot-turns <host> on|off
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
turns at work there go on to their end and no more start.

archive puts away <host>, an old host: it keeps its key and everything it reported, but leaves
Host monitoring, the machines page and the host pickers and takes no new work, even if it reports
again (host_status.archived). A host with active runs is not archived. unarchive brings it back.

add-repo adds <repo> (owner/name, GitHub URL, or owner/name:/path) to an active burst devbox and
queues cloning and Paseo project registration immediately. Pass --dir <path> when the checkout path
differs from ~/dev/<owner>/<name>.

verify requests an immediate end-to-end readiness re-check on a burst devbox.

It reaches the server with this host's key (HOST_SERVER and the key, as the host client has them),
so it runs on any enrolled host, unattended.
`

// HostsCLI is `intelligence hosts`: account settings of the account's hosts, set with this host's
// key (POST /api/hosts/{host}/intermittent, /bot-turns, /archived, and /api/devboxes/{host}/repos, /verify).
func HostsCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, HostsCLIUsage)
		return 2
	}
	if len(args) >= 1 && (args[0] == "add-repo" || args[0] == "verify") {
		return hostsDevboxCLI(ctx, args, getenv, stdout, stderr, client, usage)
	}
	var host, setting, path, done string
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
	case len(args) == 3 && args[0] == "bot-turns":
		host, setting, path = args[1], "allowed", "bot-turns"
		switch state := args[2]; state {
		case "on", "true", "yes":
			on = true
			done = "bots may run on " + host
		case "off", "false", "no":
			done = "no bot turn starts on " + host + " any more"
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
		strings.TrimRight(server, "/")+"/api/hosts/"+url.PathEscape(host)+"/"+cmp.Or(path, setting), bytes.NewReader(body))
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
