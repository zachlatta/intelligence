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

Marks <host>, one of this host's account's hosts, as one that comes and goes (on: a laptop that
sleeps or leaves the network) or as an ordinary host (off). An intermittent host gets new work
only while it is available (host_status.available); it comes back by itself when it reports.

It reaches the server with this host's key (HOST_SERVER and the key, as the host client has them),
so it runs on any enrolled host, unattended.
`

// HostsCLI is `intelligence hosts`: account settings of the account's hosts, set with this host's
// key (POST /api/hosts/{host}/intermittent).
func HostsCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, HostsCLIUsage)
		return 2
	}
	if len(args) != 3 || args[0] != "intermittent" {
		return usage(errors.New("want: intermittent <host> on|off"))
	}
	host, state := args[1], args[2]
	var on bool
	switch state {
	case "on", "true", "yes":
		on = true
	case "off", "false", "no":
	default:
		return usage(fmt.Errorf("%q: want on or off", state))
	}
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	body, _ := json.Marshal(map[string]bool{"intermittent": on})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(server, "/")+"/api/hosts/"+url.PathEscape(host)+"/intermittent", bytes.NewReader(body))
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
	if on {
		fmt.Fprintf(stdout, "%s comes and goes: it gets new work only while it is available\n", host)
	} else {
		fmt.Fprintf(stdout, "%s is an ordinary host\n", host)
	}
	return 0
}
