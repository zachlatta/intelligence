package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"
)

// ReviewHeader carries a ReviewProof. The agent socket sets it from the run's own Paseo daemon and forwards
// no agent's claim of it.
const ReviewHeader = "X-Intelligence-Runner-Review"

// ReviewVerdict is a second review as its checker gives it, by
//
//	intelligence workflow review --run <run> --train <train> --request <request> <verdict> --summary <summary>
//
// Request is new for each time a release asks, so nothing from before the asking has it.
type ReviewVerdict struct{ Run, Train, Request, Verdict, Summary string }

func (v ReviewVerdict) digest() string {
	v.Summary = strings.TrimSpace(v.Summary)
	return TrainDigest(v)
}

// ReviewProof is what a run's Paseo daemon shows of a second review: Agent made the call, and it and those
// that started it, as far up as Fresh goes, were started for its request.
type ReviewProof struct {
	Agent string   `json:"agent"`
	Fresh []string `json:"fresh"`
	Call  string   `json:"call"` // the digest of the verdict in that call
}

// ProveReview is the proof that agent gave v, with fresh the agents started for its request.
func ProveReview(agent string, v ReviewVerdict, fresh ...string) *ReviewProof {
	return &ReviewProof{Agent: agent, Fresh: fresh, Call: v.digest()}
}

// Shows says agent gave just v.
func (p *ReviewProof) Shows(agent string, v ReviewVerdict) bool {
	return p != nil && agent != "" && p.Agent == agent && p.Call == v.digest()
}

func (p ReviewProof) Encode() string {
	b, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeReviewProof reads ReviewHeader, nil when there is none, more than one, or it is malformed.
func DecodeReviewProof(vals []string) *ReviewProof {
	if len(vals) != 1 || len(vals[0]) > maxRunAgentsHeaderBytes {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(vals[0])
	if err != nil {
		return nil
	}
	var p ReviewProof
	if json.Unmarshal(b, &p) != nil || p.Agent == "" || p.Call == "" {
		return nil
	}
	return &p
}

// ReviewStarts is the kinds of timeline entry that show what an agent was started with, or that it began.
var ReviewStarts = []string{"user_message", "assistant_message", "reasoning", "tool_call"}

// StartedFor says an agent whose timeline begins with entries was started for request: the first thing in
// it is a message that has the request's id. An agent from before the request began with something else,
// whatever it was told since, and whatever any clock says.
func StartedFor(entries []json.RawMessage, request string) bool {
	for _, raw := range entries {
		var entry struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			return false
		}
		if slices.Contains(ReviewStarts, entry.Type) {
			return request != "" && entry.Type == "user_message" && strings.Contains(entry.Text, request)
		}
	}
	return false
}

// CalledBy says item, an entry of an agent's Paseo timeline, is that agent's own shell call giving v, summary
// and all. The id an agent sends with a request is only its claim; Paseo files each call under the agent that
// made it. A command that only prints or writes those words is no such call, nor is one with a value in a
// shell variable or a file.
func (v ReviewVerdict) CalledBy(item json.RawMessage) bool {
	type input struct {
		Command json.RawMessage `json:"command"`
	}
	var call struct {
		Type   string `json:"type"`
		Detail struct {
			input
			Input input `json:"input"`
		} `json:"detail"`
	}
	if json.Unmarshal(item, &call) != nil || call.Type != "tool_call" {
		return false
	}
	raw := call.Detail.Command
	if len(raw) == 0 {
		raw = call.Detail.Input.Command
	}
	var line string
	if json.Unmarshal(raw, &line) == nil {
		return v.in(shellWords(line), true)
	}
	var argv []string // some providers' tools give the arguments apart
	return json.Unmarshal(raw, &argv) == nil && v.in([][]string{argv}, true)
}

func (v ReviewVerdict) in(commands [][]string, wrapped bool) bool {
	for _, words := range commands {
		for len(words) > 0 && strings.Contains(words[0], "=") {
			words = words[1:] // a variable set for the command
		}
		if len(words) == 0 {
			continue
		}
		name := path.Base(words[0])
		if wrapped && len(words) == 3 && (name == "sh" || name == "bash" || name == "zsh") && (words[1] == "-c" || words[1] == "-lc") {
			if v.in(shellWords(words[2]), false) {
				return true
			}
			continue
		}
		if name == "intelligence" && len(words) > 3 && words[1] == "workflow" && words[2] == "review" && v.args(words[3:]) {
			return true
		}
	}
	return false
}

func (v ReviewVerdict) args(words []string) bool {
	flags := map[string]string{}
	var rest []string
	for i := 0; i < len(words); i++ {
		if len(words[i]) < 2 || words[i][0] != '-' {
			rest = append(rest, words[i])
			continue
		}
		name, value, ok := strings.Cut(strings.TrimLeft(words[i], "-"), "=")
		if name != "run" && name != "train" && name != "request" && name != "summary" {
			return false
		}
		if !ok {
			if i++; i == len(words) {
				return false
			}
			value = words[i]
		}
		flags[name] = value
	}
	return len(rest) == 1 && v.digest() == ReviewVerdict{flags["run"], flags["train"], flags["request"], rest[0], flags["summary"]}.digest()
}

// shellWords is the words of each simple command of a shell line, with quotes taken off and nothing
// expanded. It stops after a line that starts a here-document, whose text is no command, and gives nothing
// for a line with an open quote.
func shellWords(line string) [][]string {
	var out [][]string
	var words []string
	var word strings.Builder
	in, stop := false, false
	endWord := func() {
		if in {
			words = append(words, word.String())
		}
		word.Reset()
		in = false
	}
	endCommand := func() {
		endWord()
		if len(words) > 0 {
			out = append(out, words)
		}
		words = nil
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\'' || c == '"':
			in = true
			for i++; ; i++ {
				if i >= len(line) {
					return nil
				}
				if line[i] == c {
					break
				}
				if c == '"' && line[i] == '\\' && i+1 < len(line) && strings.IndexByte("\"\\$`\n", line[i+1]) >= 0 {
					if i++; line[i] == '\n' {
						continue
					}
				}
				word.WriteByte(line[i])
			}
		case c == '\\':
			if i++; i < len(line) && line[i] != '\n' {
				in = true
				word.WriteByte(line[i])
			}
		case c == '#' && !in:
			for i+1 < len(line) && line[i+1] != '\n' {
				i++
			}
		case c == '<' && i+1 < len(line) && line[i+1] == '<':
			stop = true
			endWord()
			i++
			// Its delimiter is not an argument.
			for i+1 < len(line) && strings.IndexByte("- \t", line[i+1]) >= 0 {
				i++
			}
			for i+1 < len(line) && strings.IndexByte(" \t\n;&|", line[i+1]) < 0 {
				i++
			}
		case c == '>': // a redirection such as 2>&1 or > file is no argument
			if strings.Trim(word.String(), "0123456789") == "" {
				word.Reset()
				in = false
			}
			endWord()
			for i+1 < len(line) && strings.IndexByte(">&| \t", line[i+1]) >= 0 {
				i++
			}
			for i+1 < len(line) && strings.IndexByte(" \t\n;&|()", line[i+1]) < 0 {
				i++
			}
		case c == '\n' && stop:
			endCommand()
			return out
		case c == '\n' || c == ';' || c == '&' || c == '|' || c == '(' || c == ')':
			endCommand()
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
		default:
			in = true
			word.WriteByte(c)
		}
	}
	endCommand()
	return out
}

const (
	reviewCallTries = 6
	reviewCallWait  = 500 * time.Millisecond
)

// attestReview is what the run's Paseo daemon shows of agent giving the second review in body, nil when that is
// not just this call. The call is running as it asks, so the daemon gets a moment to show it.
func (m *Manager) attestReview(ctx context.Context, r *run, agent string, body []byte) *ReviewProof {
	var move struct {
		Move    string `json:"move"`
		TrainID string `json:"trainId"`
		Request string `json:"request"`
		Verdict string `json:"verdict"`
		Summary string `json:"summary"`
	}
	if json.Unmarshal(body, &move) != nil || move.Move != "review" || move.TrainID == "" || move.Request == "" || agent == "" || len(agent) > maxRunAgentIDLen {
		return nil
	}
	v := ReviewVerdict{r.st.RunID, move.TrainID, move.Request, move.Verdict, move.Summary}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := m.Paseo(ctx, r.st.RunID)
	if err != nil || c == nil {
		return nil
	}
	list, err := c.Agents(ctx)
	if err != nil {
		return nil
	}
	parents := map[string]string{}
	for _, a := range list {
		// Reading a closed agent's timeline would start it again, and one that is closed makes no call.
		if a.Status != "closed" && a.ArchivedAt.IsZero() {
			parents[a.ID] = a.ParentAgentID()
		}
	}
	timeline := func(id string) []json.RawMessage {
		if _, loaded := parents[id]; !loaded {
			return nil
		}
		t, err := c.Timeline(ctx, id, nil)
		if err != nil {
			return nil
		}
		items := make([]json.RawMessage, 0, len(t.Entries))
		for _, entry := range t.Entries {
			items = append(items, entry.Item)
		}
		return items
	}
	var own []json.RawMessage
	for try := 0; ; try++ {
		if own = timeline(agent); len(own) == 0 {
			return nil
		}
		if slices.ContainsFunc(own, v.CalledBy) {
			break
		}
		if try == reviewCallTries-1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reviewCallWait):
		}
	}
	var fresh []string
	for at, items := agent, own; StartedFor(items, v.Request) && !slices.Contains(fresh, at); {
		fresh = append(fresh, at)
		at = parents[at]
		items = timeline(at)
	}
	return ProveReview(agent, v, fresh...)
}

func (p agentProxy) stampReview(ctx context.Context, h http.Header, agent string, body []byte) {
	if proof := p.m.attestReview(ctx, p.r, agent, body); proof != nil {
		h.Set(ReviewHeader, proof.Encode())
	}
}
