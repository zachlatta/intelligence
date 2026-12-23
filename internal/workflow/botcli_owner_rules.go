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
	"strings"
	"time"
)

const ownerRulesPath = "/api/bots/owner-rules"

// ownerRulesGet prints the owner's standing rules, read with token or, when it is empty, this host's key.
func (c agentTokenClient) ownerRulesGet(token string, asJSON bool) int {
	ans := c.do(http.MethodGet, ownerRulesPath, token, nil)
	if asJSON || ans.err != nil || ans.status != http.StatusOK {
		return c.printJSON(ans)
	}
	var rules struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(ans.body, &rules); err != nil {
		fmt.Fprintln(c.stderr, err)
		return 1
	}
	if text := strings.TrimRight(rules.Content, "\n"); text != "" {
		fmt.Fprintln(c.stdout, text)
	}
	return 0
}

// ownerRulesSet replaces the owner's standing rules as the owner, with the browser session whose
// cookie value is in sessionFile, else in INTELLIGENCE_SESSION_COOKIE: never on the command line,
// which other processes can read.
func (c agentTokenClient) ownerRulesSet(sessionFile, content, expect string) int {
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
		fmt.Fprintln(c.stderr, "only the account's owner sets the standing rules: give --session-file (or INTELLIGENCE_SESSION_COOKIE), or edit them in /bots")
		return 1
	}
	body := map[string]any{"content": content}
	if expect != "" {
		body["expectSha256"] = expect
	}
	return c.printJSON(c.asOwner(http.MethodPut, ownerRulesPath, session, body))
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
