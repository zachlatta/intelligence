package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// maxRequestItems bounds a list, which holds a turn for as long as it takes to send.
const maxRequestItems = 500

const requestListHelp = `  request --file <path>|- [--turn <id>]
      A JSON list of at most 500 old requests whose end is unknown, such as [{"op": "<command>", "id": 12, "why": "..."}],
      each with what its command takes. It touches no other request. Each stands alone, with a line of result.
      Exit 1 when any failed; safe to send again.`

// readRequestList is the items of file, each still to be read by itself.
func readRequestList(file string, readText func(string, string) (string, error)) ([]json.RawMessage, error) {
	if strings.TrimSpace(file) == "" {
		return nil, errors.New("--file needs a path, or - for standard input")
	}
	if file != "-" {
		file = "@" + file
	}
	text, err := readText("--file", file)
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, fmt.Errorf("--file wants a JSON list: %w", err)
	}
	if len(list) == 0 || len(list) > maxRequestItems {
		return nil, fmt.Errorf("--file has %d requests, want 1 to %d", len(list), maxRequestItems)
	}
	return list, nil
}

// requestList sends each item by itself, says in a line what came of it, and fails when any was not
// settled. Each is marked old: the server then leaves any request alone that is not an old one whose
// end is unknown, so that a list can be sent again however things stand by then. What took effect
// before is no failure.
func (c agentTokenClient) requestList(path string, list []json.RawMessage) int {
	failed, reached := 0, true
	for i, raw := range list {
		name, body, err := requestItem(raw)
		if name == "" {
			name = fmt.Sprintf("item %d", i+1)
		}
		result := ""
		switch {
		case err != nil:
			result = "refused: " + oneLine(err.Error())
		case !reached:
			result = "not sent"
		default:
			result, reached = requestResult(c.do(http.MethodPost, path, "", body))
		}
		if result != "ok" && result != "already so" {
			failed++
		}
		_, _ = fmt.Fprintf(c.stdout, "%s: %s\n", oneLine(name), result)
	}
	if failed > 0 {
		_, _ = fmt.Fprintf(c.stderr, "%d of %d requests were not settled. Correct them and send the list again.\n", failed, len(list))
		return 1
	}
	return 0
}

// requestItem is one item as it is sent, and its name in the result: its id and op, "" without them.
func requestItem(raw json.RawMessage) (name string, body map[string]json.RawMessage, err error) {
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return "", nil, errors.New(`want {"op", "id", ...}`)
	}
	for field := range body {
		if field != strings.ToLower(field) { // the server reads a field in any case: one could pass for another
			return "", nil, fmt.Errorf("there is no field %q", field)
		}
	}
	var id int64
	var op string
	if json.Unmarshal(body["id"], &id) == nil && json.Unmarshal(body["op"], &op) == nil && id > 0 && op != "" {
		name = fmt.Sprintf("%d %s", id, op)
	}
	body["old"] = json.RawMessage("true")
	return name, body, nil
}

// requestResult says what came of one item. reached is false when the server gave no answer: then the
// item can have taken effect or not, and the next one would fare no better.
func requestResult(a agentTokenAnswer) (result string, reached bool) {
	if a.err != nil {
		return "no answer: " + oneLine(a.err.Error()), false
	}
	if a.status/100 != 2 {
		what := "refused"
		if a.status >= 500 {
			what = "failed"
		}
		return fmt.Sprintf("%s: %s (%d)", what, oneLine(a.message()), a.status), true
	}
	var out struct {
		Already bool `json:"already"`
	}
	if err := json.Unmarshal(a.body, &out); err != nil {
		return "no answer: " + oneLine(err.Error()), false
	}
	if out.Already {
		return "already so", true
	}
	return "ok", true
}

// oneLine keeps a result on its own line, whatever the item or the server said.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
