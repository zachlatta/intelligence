package runner_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// wordModel stands in for the providers behind the gateway: it knows a word only when the request it is asked with has it.
type wordModel struct{ t *testing.T }

var toldWord = regexp.MustCompile(`secret word is ([a-z]+)`)

func (m wordModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var in struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(b, &in)
	text, size := "I know no word.", len(b)/4
	if all := toldWord.FindAllSubmatch(b, -1); all != nil {
		text = "The word: " + string(all[len(all)-1][1]) + "."
	}
	type o = map[string]any
	answer := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	events := func(evs ...o) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range evs {
			if e["type"] != nil {
				_, _ = fmt.Fprintf(w, "event: %s\n", e["type"])
			}
			b, _ := json.Marshal(e)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		}
	}
	id := fmt.Sprint(time.Now().UnixNano())
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/v1/messages/count_tokens"):
		answer(o{"input_tokens": size})
	case strings.HasSuffix(p, "/v1/messages"):
		msg := o{"id": "msg_" + id, "type": "message", "role": "assistant", "model": in.Model, "content": []o{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": o{"input_tokens": 5, "cache_creation_input_tokens": size, "cache_read_input_tokens": 0, "output_tokens": 1}}
		if !in.Stream {
			msg["content"], msg["stop_reason"] = []o{{"type": "text", "text": text}}, "end_turn"
			answer(msg)
			return
		}
		events(o{"type": "message_start", "message": msg}, o{"type": "content_block_start", "index": 0, "content_block": o{"type": "text", "text": ""}},
			o{"type": "content_block_delta", "index": 0, "delta": o{"type": "text_delta", "text": text}}, o{"type": "content_block_stop", "index": 0},
			o{"type": "message_delta", "delta": o{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": o{"output_tokens": 7}}, o{"type": "message_stop"})
	case strings.HasSuffix(p, "/responses"):
		item := o{"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": []o{{"type": "output_text", "text": text, "annotations": []o{}}}}
		events(o{"type": "response.created", "response": o{"id": "resp_" + id, "object": "response", "status": "in_progress", "output": []o{}}},
			o{"type": "response.output_item.done", "output_index": 0, "item": item},
			o{"type": "response.completed", "response": o{"id": "resp_" + id, "object": "response", "status": "completed", "output": []o{item},
				"usage": o{"input_tokens": size, "input_tokens_details": o{"cached_tokens": 0}, "output_tokens": 5, "output_tokens_details": o{"reasoning_tokens": 0}, "total_tokens": size + 5}}})
	case strings.Contains(p, "streamGenerateContent"):
		events(o{"response": o{"candidates": []o{{"content": o{"role": "model", "parts": []o{{"text": text}}}, "finishReason": "STOP"}},
			"usageMetadata": o{"promptTokenCount": size, "candidatesTokenCount": 5, "totalTokenCount": size + 5}, "modelVersion": "test"}, "traceId": "t"})
	case strings.Contains(p, "loadCodeAssist"):
		tier := o{"id": "free-tier", "name": "x", "isDefault": true}
		answer(o{"currentTier": tier, "allowedTiers": []o{tier}, "cloudaicompanionProject": "p", "paidTier": o{"id": "g1-pro-tier", "name": "x"}})
	case strings.Contains(p, "fetchAvailableModels"):
		answer(o{"models": o{"gemini-3-flash": o{"displayName": "Gemini 3 Flash", "model": "MODEL_PLACEHOLDER_M18", "apiProvider": "API_PROVIDER_GOOGLE_GEMINI",
			"modelProvider": "MODEL_PROVIDER_GOOGLE", "quotaInfo": o{"remainingFraction": 1}, "supportsThinking": true, "recommended": true, "maxTokens": 1000000, "maxOutputTokens": 65536}},
			"defaultAgentModelId": "gemini-3-flash", "agentModelSorts": []o{{"displayName": "Recommended", "groups": []o{{"modelIds": []string{"gemini-3-flash"}}}}}})
	default:
		answer(o{"data": []o{}, "models": []o{}})
	}
}

// runtimeImage is the published runtime image, by digest, if this machine has it: the registry's is private.
func runtimeImage(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Docker test in -short mode")
	}
	const name = "ghcr.io/zachlatta/intelligence-runtime"
	out, err := exec.Command("docker", "image", "ls", "--digests", "--format", "{{.Digest}}", name).Output()
	if err != nil {
		if runner.RequireDocker() {
			t.Fatal(err)
		}
		t.Skipf("no Docker: %v", err)
	}
	for d := range strings.FieldsSeq(string(out)) {
		if strings.HasPrefix(d, "sha256:") {
			return name + "@" + d
		}
	}
	const none = "this machine has no runtime image (deploy/runtime/README.md)"
	if runner.RequireDocker() {
		t.Fatal(none)
	}
	t.Skip(none)
	return ""
}

// sessionTurns runs one provider's turns, each in a container of its own.
type sessionTurns struct {
	t               *testing.T
	host            *runner.BotTurnsOnDocker
	w               *hostclient.Watcher
	image           string
	provider, model string
}

type endedTurn struct {
	id, container string
	res           hostclient.CommandResult
	fin           runner.BotTurnFinish
	bot, lane     string
}

func (s *sessionTurns) execute(kind string, args any) hostclient.CommandResult {
	s.t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		s.t.Fatal(err)
	}
	res, err := s.w.Execute(s.t.Context(), hostclient.Command{ID: runner.RandomRunID(s.t), Kind: kind, Args: b})
	if err != nil {
		s.t.Fatalf("%s: %v", kind, err)
	}
	return res
}

// ask runs one turn of bot's lane to its answer. from: the turn whose session it is to go on with.
func (s *sessionTurns) ask(bot, lane, text string, from *endedTurn) *endedTurn {
	s.t.Helper()
	id, finished := s.host.Turn(s.t)
	ses := &hostclient.BotContainerSession{LaneID: lane}
	if from != nil {
		ses.Resume = &hostclient.BotSessionResume{TurnID: from.id, SessionID: from.fin.Session.ID}
	}
	began := time.Now()
	res := s.execute(hostclient.BotTurnStartKind, hostclient.BotTurnStartArgs{BotID: bot, TurnID: id, LaneID: lane, Provider: s.provider, Model: s.model,
		Prompt: "You are a bot. Answer in one line.\n\n" + text, TurnPrompt: text,
		Container: &hostclient.BotContainerSpec{Image: s.image, Providers: []string{s.provider}, TTLSeconds: 600, Session: ses}})
	started := time.Since(began)
	name, err := runner.ContainerName(id, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	out := &endedTurn{id: id, container: name, res: res, bot: bot, lane: lane}
	select {
	case out.fin = <-finished:
	case <-time.After(2 * time.Minute):
		s.t.Fatal("the turn never finished")
	}
	if out.fin.Error != "" || out.fin.Session == nil || out.fin.Session.ID == "" || out.fin.Session.ContextTokens == 0 {
		s.t.Fatalf("finish = %+v %+v", out.fin, out.fin.Session)
	}
	s.t.Logf("%s: went on: %v %s: %q after %s, its agent at work after %s", s.provider, res.Reused, res.ReuseSkipReason, out.fin.Answer,
		time.Since(began).Round(100*time.Millisecond), started.Round(100*time.Millisecond))
	return out
}

// end collects the turn, keeping its session: then its container and its credential are gone.
func (s *sessionTurns) end(x *endedTurn) {
	s.t.Helper()
	res := s.execute(hostclient.BotWorkspaceCollectKind, hostclient.BotWorkspaceCollectArgs{BotID: x.bot, TurnID: x.id, LaneID: x.lane, Container: true,
		KeepSession: &hostclient.BotSessionKeep{LaneID: x.lane, Provider: s.provider, Model: s.model, SessionID: x.fin.Session.ID}})
	if res.BotSession == nil || !res.BotSession.Kept {
		s.t.Fatalf("its session = %+v", res.BotSession)
	}
	if out, err := exec.Command("docker", "container", "inspect", x.container).CombinedOutput(); err == nil || !strings.Contains(strings.ToLower(string(out)), "no such container") {
		s.t.Fatalf("its container is still there: %v %.200s", err, out)
	}
	if !slices.Contains(s.host.Revoked(), "irt_"+x.container) {
		s.t.Fatal("its credential is not revoked")
	}
}

func (s *sessionTurns) wants(x *endedTurn, answer string, reused bool, why string) {
	s.t.Helper()
	if !strings.Contains(x.fin.Answer, answer) || x.res.Reused != reused || x.res.ReuseSkipReason != why {
		s.t.Fatalf("answered %q, went on %v, %q; want %q, %v, %q", x.fin.Answer, x.res.Reused, x.res.ReuseSkipReason, answer, reused, why)
	}
}

// TestABotsSessionOnDocker is a bot's session for real, with the runtime image's own Paseo and agent CLIs and a model
// that knows only what it is sent: what a turn was told, the next turn of the same bot and lane knows, in a new
// container, when the first and its credential are gone. Another bot's turn, another lane's, and one that is not to go on
// (as after a change of the shared rules) do not. It needs what TestEnvironmentOnDocker needs, and the runtime image.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestABotsSessionOnDocker -v ./internal/runner
func TestABotsSessionOnDocker(t *testing.T) {
	image := runtimeImage(t)
	const told, asked, known, unknown = "The secret word is maple. Remember it.", "What was the word?", "The word: maple.", "I know no word."
	host := runner.NewBotTurnsOnDocker(t, wordModel{t}) // one for all: a rig removes the host's fence as it ends, if it made it
	for _, p := range []struct{ provider, model string }{{"claude", "claude-opus-5-5"}, {"codex", "gpt-5.5"}, {"antigravity", "gemini-3-flash"}} {
		t.Run(p.provider, func(t *testing.T) {
			t.Parallel()
			s := &sessionTurns{t: t, host: host, image: image, provider: p.provider, model: p.model,
				w: &hostclient.Watcher{RunContainers: host.Manager, BotsDir: t.TempDir()}}
			bot, bot2, lane, lane2 := runner.RandomRunID(t), runner.RandomRunID(t), runner.RandomRunID(t), runner.RandomRunID(t)

			one := s.ask(bot, lane, told, nil)
			s.wants(one, known, false, "")
			s.end(one)

			// Under the right name of the session and its turn, but not the right bot or lane.
			s.wants(s.ask(bot2, lane, asked, one), unknown, false, "session_missing")
			s.wants(s.ask(bot, lane2, asked, one), unknown, false, "session_missing")

			two := s.ask(bot, lane, asked, one)
			s.wants(two, known, true, "")
			if two.fin.Session.ID != one.fin.Session.ID || two.container == one.container {
				t.Fatalf("session %s in %s, then %s in %s", one.fin.Session.ID, one.container, two.fin.Session.ID, two.container)
			}
			s.end(two)
			for turn, prompt := range map[*endedTurn]string{one: told, two: asked} {
				tr := host.Transcript(turn.id)
				var messages, answers []string
				for _, e := range tr.Entries {
					var item struct{ Type, Text string }
					if err := json.Unmarshal(e.Item, &item); err != nil {
						t.Fatal(err)
					}
					switch item.Type {
					case "user_message":
						messages = append(messages, item.Text)
					case "assistant_message":
						answers = append(answers, item.Text)
					}
				}
				if tr.AgentID != turn.res.AgentID || len(messages) != 1 || !strings.Contains(messages[0], prompt) || !strings.Contains(strings.Join(answers, ""), known) {
					t.Fatalf("expected this turn's message and answer, got %d entries, %d messages and %d answers", len(tr.Entries), len(messages), len(answers))
				}
			}

			three := s.ask(bot, lane, asked, two)
			s.wants(three, known, true, "")
			// The agent spoils its own session: the next turn starts anew in the same container, with the whole prompt.
			dir, err := host.BotDir(three.id)
			if err != nil {
				t.Fatal(err)
			}
			spoiled := 0
			err = filepath.Walk(filepath.Join(filepath.Dir(dir), "home"), func(f string, st os.FileInfo, err error) error {
				if err != nil || !st.Mode().IsRegular() || !strings.Contains(st.Name(), three.fin.Session.ID) || !strings.Contains(f, "/projects/") && !strings.Contains(f, "/sessions/") && !strings.Contains(f, "/conversations/") {
					return nil
				}
				spoiled++
				return os.WriteFile(f, []byte("not a session\n"), 0o600)
			})
			if err != nil || spoiled == 0 {
				t.Fatalf("spoiled %d files: %v", spoiled, err)
			}
			s.end(three)
			four := s.ask(bot, lane, asked, three)
			if four.res.Reused && four.fin.Session.ResumeFailed == "" || !strings.Contains(four.fin.Answer, unknown) {
				t.Fatalf("a spoiled session: %+v %+v %+v", four.res, four.fin, four.fin.Session)
			}
			s.end(four)

			// The server names no session: the shared rules changed, or another rule says so.
			s.wants(s.ask(bot, lane, asked, nil), unknown, false, "")
			if left, _ := filepath.Glob(filepath.Join(host.State, "bot-sessions", bot, "*", "meta.json")); len(left) != 0 {
				t.Fatalf("still kept: %v", left)
			}
		})
	}
}
