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
)

// HostsCLIUsage is `intelligence hosts`'s help.
const HostsCLIUsage = `usage: intelligence hosts intermittent <host> on|off
       intelligence hosts archive <host>
       intelligence hosts unarchive <host>

intermittent marks <host>, one of this host's account's hosts, as one that comes and goes (on: a
laptop that sleeps or leaves the network) or as an ordinary host (off). An intermittent host gets
new work only while it is available (host_status.available); it comes back by itself when it
reports.

archive puts away <host>, an old host: it keeps its key and everything it reported, but leaves
Host monitoring, the machines page and the host pickers and takes no new work, even if it reports
again (host_status.archived). A host with active runs is not archived. unarchive brings it back.

It reaches the server with this host's key (HOST_SERVER and the key, as the host client has them),
so it runs on any enrolled host, unattended.
`

// HostsCLI is `intelligence hosts`: account settings of the account's hosts, set with this host's
// key (POST /api/hosts/{host}/intermittent and POST /api/hosts/{host}/archived).
func HostsCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, HostsCLIUsage)
		return 2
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
		return usage(errors.New("want: intermittent <host> on|off, archive <host> or unarchive <host>"))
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
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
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
