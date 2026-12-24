package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// botProfileUsage is the help of `intelligence bot profile`.
const botProfileUsage = `  intelligence bot profile get [--turn <id>] [--json]
      Any bot or agent (this host's key, or a token's with --token-file or --token). The text goes to standard output, and
      its sha256 to standard error.
  In the primary bot's turn, on the owner's own words only: in a turn that answers just them, or to add a note that waits
  (--note, or --evidence-message with the message it rests on; each note once):
  intelligence bot profile append [--turn <id>] --text <line>|@<file>|- --reason <why> [--evidence-message <message id>] [--note <id>[,...]]
      Adds the lines it does not have yet at its end.
  intelligence bot profile write [--turn <id>] --content <text>|@<file>|- --expect <sha256>|new --reason <why>
      [--evidence-message <message id>] [--note <id>[,...]]      (replaces it all: to edit, merge or remove lines)
  intelligence bot profile note [--turn <id>] --dismiss <id>[,...]      (a note that does not belong there)
  In another bot's turn that answers just the owner, to pass on what they told it for every bot (--owner-message names an
  earlier message of theirs to that bot):
  intelligence bot profile note [--turn <id>] --text <line> [--owner-message <message id>]
  As the owner only (no token or key may; /bots, About you, does it too). The file holds the value of the
  intelligence_session cookie of a signed-in browser (or set INTELLIGENCE_SESSION_COOKIE):
  intelligence bot profile set --content <text>|@<file>|- [--expect <sha256>|new] --session-file <path>`

// botProfileArgs is a parsed `intelligence bot profile` (or owner-rules) command.
type botProfileArgs struct {
	cmd, sub                      string
	visited                       map[string]bool
	json, inTurn                  bool
	text, content, expect, reason string
	sessionFile, notes, dismiss   string
	evidenceMessage, ownerMessage int64
	readText                      func(flagName, raw string) (string, error)
	turnPath                      func(action string) (string, error)
	token                         func() (string, error)
}

// profile is `intelligence bot profile get|set|append|write|note`, and owner-rules get|set.
func (c agentTokenClient) profile(a botProfileArgs) int {
	usage := func(err error) int {
		fmt.Fprintf(c.stderr, "%v\n\nusage:\n%s\n", err, botProfileUsage)
		return 2
	}
	path := "/api/bots/" + a.cmd
	inTurn := func(body map[string]any) int {
		p, err := a.turnPath("/owner-profile")
		if err != nil {
			return usage(err)
		}
		return c.printJSON(c.do(http.MethodPost, p, "", body))
	}
	switch {
	case a.sub == "get" && a.inTurn && a.cmd == "profile":
		p, err := a.turnPath("/owner-profile")
		if err != nil {
			return usage(err)
		}
		return c.profileGet(c.do(http.MethodPost, p, "", map[string]any{"op": "get"}), a.json, true)
	case a.sub == "get":
		token, err := a.token()
		if err != nil {
			fmt.Fprintln(c.stderr, err)
			return 1
		}
		return c.profileGet(c.do(http.MethodGet, path, token, nil), a.json, a.cmd == "profile")
	case a.sub == "set":
		if !a.visited["content"] {
			return usage(fmt.Errorf("%s set needs --content <text>|@<file>|-", a.cmd))
		}
		text, err := a.readText("--content", a.content)
		if err != nil {
			return usage(err)
		}
		return c.ownerRulesSet(path, a.sessionFile, text, a.expect)
	case a.cmd == "profile" && (a.sub == "append" || a.sub == "write"):
		body := map[string]any{"op": a.sub, "reason": a.reason}
		if strings.TrimSpace(a.reason) == "" {
			return usage(fmt.Errorf("profile %s needs --reason <why>, in a few words the owner reads", a.sub))
		}
		flagName, raw, key := "text", a.text, "text"
		if a.sub == "write" {
			flagName, raw, key = "content", a.content, "content"
			if a.expect == "" {
				return usage(errors.New("profile write needs --expect <sha256>, as profile get gives it, or new"))
			}
			body["expectSha256"] = a.expect
		}
		if !a.visited[flagName] {
			return usage(fmt.Errorf("profile %s needs --%s <text>|@<file>|-", a.sub, flagName))
		}
		text, err := a.readText("--"+flagName, raw)
		if err != nil {
			return usage(err)
		}
		body[key] = text
		if a.evidenceMessage != 0 {
			body["evidenceMessage"] = a.evidenceMessage
		}
		if a.notes != "" {
			ids, err := idList("--note", a.notes)
			if err != nil {
				return usage(err)
			}
			body["notes"] = ids
		}
		return inTurn(body)
	case a.cmd == "profile" && a.sub == "note" && a.dismiss != "":
		ids, err := idList("--dismiss", a.dismiss)
		if err != nil {
			return usage(err)
		}
		return inTurn(map[string]any{"op": "dismiss", "notes": ids})
	case a.cmd == "profile" && a.sub == "note":
		text, err := a.readText("--text", a.text)
		if err != nil || strings.TrimSpace(text) == "" {
			return usage(errors.Join(errors.New("profile note needs --text <line>: what the owner wants every bot to know"), err))
		}
		body := map[string]any{"op": "note", "text": text}
		if a.ownerMessage != 0 {
			body["ownerMessage"] = a.ownerMessage
		}
		return inTurn(body)
	case a.cmd == "profile":
		return usage(fmt.Errorf("profile %q: want get, append, write, note or set", a.sub))
	}
	return usage(fmt.Errorf("owner-rules %q: want get or set", a.sub))
}

// idList is the ids in raw, separated by commas.
func idList(flagName, raw string) ([]int64, error) {
	var ids []int64
	for s := range strings.SplitSeq(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("%s takes ids: %s 12,15", flagName, flagName)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// profileGet prints About you from ans: its text, and with sum its SHA-256 to standard error, or
// the whole answer as JSON.
func (c agentTokenClient) profileGet(ans agentTokenAnswer, asJSON, sum bool) int {
	if asJSON || ans.err != nil || ans.status != http.StatusOK {
		return c.printJSON(ans)
	}
	var about struct {
		Content string `json:"content"`
		SHA256  string `json:"sha256"`
	}
	if err := json.Unmarshal(ans.body, &about); err != nil {
		fmt.Fprintln(c.stderr, err)
		return 1
	}
	if text := strings.TrimRight(about.Content, "\n"); text != "" {
		fmt.Fprintln(c.stdout, text)
	}
	if sum {
		if about.SHA256 == "" {
			about.SHA256 = "new (nothing is written yet)"
		}
		fmt.Fprintln(c.stderr, "sha256:", about.SHA256)
	}
	return 0
}

// ownerRulesSet replaces About you, at path, as the owner, with the browser session whose
// cookie value is in sessionFile, else in INTELLIGENCE_SESSION_COOKIE: never on the command line,
// which other processes can read.
func (c agentTokenClient) ownerRulesSet(path, sessionFile, content, expect string) int {
	session := c.getenv("INTELLIGENCE_SESSION_COOKIE")
	if sessionFile != "" {
		b, err := os.ReadFile(sessionFile)
		if err != nil {
			fmt.Fprintln(c.stderr, "--session-file:", err)
			return 1
		}
		session = string(b)
	}
	session = strings.TrimPrefix(strings.TrimSpace(session), "intelligence_session=")
	if session == "" {
		fmt.Fprintln(c.stderr, "only the account's owner sets About you: give --session-file (or INTELLIGENCE_SESSION_COOKIE), or edit it in /bots")
		return 1
	}
	body := map[string]any{"content": content}
	if expect != "" {
		body["expectSha256"] = expect
	}
	return c.printJSON(c.asOwner(http.MethodPut, path, session, body))
}

// asOwner sends body to path with a browser session's cookie in place of a key or token.
func (c agentTokenClient) asOwner(method, path, session string, body any) agentTokenAnswer {
	server, _, err := hostConfig(c.getenv)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(server, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "intelligence_session", Value: session})
	resp, err := HostClient(c.getenv, c.client).Do(req)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		err = errors.Join(errors.New("reading the server's answer"), err)
	}
	return agentTokenAnswer{status: resp.StatusCode, body: answer, err: err}
}
