package hostclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A container bot's session (docs/bots.md, V2 container turns): each turn has a container of its own, and the
// provider's session goes from one to the next. The start names the session of the lane's last turn; the host puts its
// file in the new container (runner.BotSession), has the container's Paseo import it, and sends the agent the turn's own
// prompt. Whatever is wrong with it, a new agent gets the whole prompt instead, in the same container and turn.

// BotSessionDropKind deletes the session a host keeps for a bot's lane.
const BotSessionDropKind = "bot_session_drop"

// BotContainerSession is a turn's part in its lane's session: what it leaves may be gone on with, and Resume is what it
// goes on with. A host that does not report BotSessions refuses it, so the server never sends it one.
type BotContainerSession struct {
	LaneID string            `json:"laneId"`
	Resume *BotSessionResume `json:"resume,omitempty"`
}

// BotSessionResume is the session that turn TurnID of the same lane, on the same provider and model, ended with.
type BotSessionResume struct {
	TurnID    string `json:"turnId"`
	SessionID string `json:"sessionId"`
}

// BotSessionKeep has a collect keep the turn's session for the lane's next turn, as its container goes.
type BotSessionKeep struct {
	LaneID    string `json:"laneId"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	SessionID string `json:"sessionId"`
}

// BotSessionKept says whether the host has the session a collect asked it to keep, and if not, why.
type BotSessionKept struct {
	Kept   bool   `json:"kept"`
	Reason string `json:"reason,omitempty"`
}

// BotSessionDropArgs delete what the host keeps for a bot's lane, if it is still what turn TurnID ended with.
type BotSessionDropArgs struct {
	BotID  string `json:"botId"`
	LaneID string `json:"lane"` // not laneId, which has the queue hold a command for a host's lane folders
	TurnID string `json:"turnId"`
}

// BotSessions is what a host with its runner on (runner.Manager) adds for the sessions of container bots.
type BotSessions interface {
	PutBotSession(turnID string, s runner.BotSession) error
	KeepBotSession(s runner.BotSession) error
	BotSessionKept(s runner.BotSession) (bool, string)
	DropBotSession(botID, laneID, turnID string) error
}

var _ BotSessions = (*runner.Manager)(nil)

// botSessions is nil when the host keeps none.
func (w *Watcher) botSessions() BotSessions {
	s, _ := w.RunContainers.(BotSessions)
	return s
}

// Resumes is whether the turn was asked to go on with its lane's session.
func (s *BotContainerSpec) Resumes() bool {
	return s != nil && s.Session != nil && s.Session.Resume != nil
}

func (s *BotContainerSession) check(a BotTurnStartArgs) error {
	switch {
	case s == nil:
		return nil
	case a.IsolatedSession:
		return errors.New("bot_turn_start: an isolated turn has no session to go on with or leave")
	case s.Resume != nil && strings.TrimSpace(a.TurnPrompt) == "":
		return errors.New("bot_turn_start: a turn that goes on with a session needs its turnPrompt")
	case !botUUIDRe.MatchString(s.LaneID),
		s.Resume != nil && (!botUUIDRe.MatchString(s.Resume.TurnID) || !botUUIDRe.MatchString(s.Resume.SessionID)):
		return errors.New("bot_turn_start: a session needs the lower-case UUIDs of its lane, turn and session")
	}
	return nil
}

func parseBotSessionDrop(decode func(any) error) (any, error) {
	var a BotSessionDropArgs
	if err := decode(&a); err != nil {
		return nil, err
	}
	if !botUUIDRe.MatchString(a.BotID) || !botUUIDRe.MatchString(a.LaneID) || !botUUIDRe.MatchString(a.TurnID) {
		return nil, errors.New("bot_session_drop needs the lower-case UUIDs of its bot, lane and turn")
	}
	return a, nil
}

func (w *Watcher) dropBotSession(a BotSessionDropArgs) (CommandResult, error) {
	k := w.botSessions()
	if k == nil {
		return CommandResult{}, errors.New("this host cannot delete a bot's session (HOST_RUNNER is off)") // an earlier run of it may have kept one
	}
	return CommandResult{}, k.DropBotSession(a.BotID, a.LaneID, a.TurnID)
}

func (a BotWorkspaceCollectArgs) session() runner.BotSession {
	k := a.KeepSession
	return runner.BotSession{BotID: a.BotID, LaneID: k.LaneID, TurnID: a.TurnID, Provider: k.Provider, Model: k.Model, SessionID: k.SessionID}
}

// keepSession asks for a's session to be kept as the container goes. Not being able to is no reason to keep the container.
func (w *Watcher) keepSession(a BotWorkspaceCollectArgs) {
	k := w.botSessions()
	if a.KeepSession == nil || a.Discard || k == nil {
		return
	}
	if err := k.KeepBotSession(a.session()); err != nil && !errors.Is(err, runner.ErrNoRun) { // gone: an earlier collect may have kept it
		log.Printf("bot turn %s: its session is not kept: %v", a.TurnID, err)
	}
}

// keptSession is what became of it, once the container is gone; nil when nothing was asked.
func (w *Watcher) keptSession(a BotWorkspaceCollectArgs) *BotSessionKept {
	if a.KeepSession == nil || a.Discard {
		return nil
	}
	k := w.botSessions()
	if k == nil {
		return &BotSessionKept{Reason: "not_kept"}
	}
	kept, why := k.BotSessionKept(a.session())
	if kept {
		return &BotSessionKept{Kept: true}
	}
	return &BotSessionKept{Reason: cmp.Or(why, "not_kept")}
}

// botResumeLimit bounds each step of going on with a session: past it the turn starts anew.
const botResumeLimit = time.Minute

// Why a turn did not go on with the session it was to: the host's session_break_reasons for a container.
const (
	skipSessionMissing = "session_missing" // the host has it no more
	skipSessionPut     = "session_not_put" // it could not be put in the container
	skipImport         = "session_import_failed"
	skipWrongSession   = "session_wrong" // the agent has another session, or none of its history
	skipSettings       = "session_settings_failed"
	skipSend           = "send_refused"
	skipSessionFailed  = "session_failed" // the provider would not go on with it
)

// resumeBotSession has the turn go on with the session its start names. It answers why it does not, and errors only
// when the agent may have got the turn (a new agent would then run it a second time) or no agent can be given it
// (botStartMark.set).
func (w *Watcher) resumeBotSession(ctx context.Context, c *paseo.Client, cmd Command, a BotTurnStartArgs, workspace string, clock *botStartClock) (res CommandResult, from *paseo.Cursor, why string, err error) {
	k, s := w.botSessions(), a.Container.Session
	if s == nil || k == nil {
		return res, nil, "", nil
	}
	if s.Resume == nil { // what the lane left is not gone on with
		if err := k.DropBotSession(a.BotID, s.LaneID, ""); err != nil {
			log.Printf("bot turn %s: dropping its lane's old session: %v", a.TurnID, err)
		}
		return res, nil, "", nil
	}
	skip := func(why string, err error) (CommandResult, *paseo.Cursor, string, error) {
		log.Printf("bot turn %s starts anew: %s: %v", a.TurnID, why, err)
		return CommandResult{}, nil, why, nil
	}
	err = k.PutBotSession(a.TurnID, runner.BotSession{BotID: a.BotID, LaneID: s.LaneID, TurnID: s.Resume.TurnID, Provider: a.Provider, Model: a.Model, SessionID: s.Resume.SessionID})
	if derr := k.DropBotSession(a.BotID, s.LaneID, ""); derr != nil { // one that is not this turn's is of no use to any
		log.Printf("bot turn %s: dropping its lane's old session: %v", a.TurnID, derr)
	}
	times := clock.times.Container
	clock.lap(&times.SessionWriteMs)
	if errors.Is(err, runner.ErrNoBotSession) {
		return skip(skipSessionMissing, err)
	} else if err != nil {
		return skip(skipSessionPut, err)
	}
	ictx, cancel := context.WithTimeout(ctx, botResumeLimit)
	defer cancel()
	labels := map[string]string{botLabel: a.BotID, botTurnLabel: a.TurnID}
	maps.Copy(labels, a.Labels)
	ag, err := c.ImportAgent(ictx, paseo.ImportAgent{WorkspaceID: workspace, Cwd: runner.BotWorkDir, Provider: a.Provider, SessionID: s.Resume.SessionID, Labels: labels})
	clock.lap(&times.SessionImportMs)
	if err != nil {
		return skip(skipImport, err)
	}
	leave := func(why string, err error) (CommandResult, *paseo.Cursor, string, error) {
		if aerr := c.ArchiveAgent(ictx, ag.ID); aerr != nil { // it has no turn, so it does nothing
			log.Printf("bot turn %s: archiving the agent it does not go on with: %v", a.TurnID, aerr)
		}
		return skip(why, err)
	}
	if got := ag.NativeSessionID(); got != s.Resume.SessionID {
		return leave(skipWrongSession, fmt.Errorf("the agent has session %.60q", got))
	}
	old, err := c.Timeline(ictx, ag.ID, nil)
	clock.lap(&times.HistoryMs)
	if err != nil {
		return leave(skipImport, err)
	}
	if !old.HasMessage() { // Claude's import of a file it cannot read succeeds, with nothing in it
		return leave(skipWrongSession, errors.New("the agent has none of its history"))
	}
	// An imported agent has its provider's own settings, and its usual mode asks before it acts.
	if a.Model != "" {
		err = c.SetAgentModel(ictx, ag.ID, a.Model)
	}
	if err == nil && a.Thinking != "" {
		err = c.SetAgentThinking(ictx, ag.ID, a.Thinking)
	}
	if mode := cmp.Or(a.Mode, paseo.UnattendedMode(a.Provider)); err == nil && mode != "" {
		err = c.SetAgentMode(ictx, ag.ID, mode)
	}
	clock.lap(&times.SettingsMs)
	if err != nil {
		return leave(skipSettings, err)
	}
	times.HandoffUnixMs = clock.last.UnixMilli()
	if err := cmd.mark.set(); err != nil {
		return CommandResult{}, nil, "", err
	}
	err = c.SendMessage(ctx, ag.ID, a.TurnPrompt, cmd.ID, paseo.Steer)
	clock.lap(&clock.times.SendMs)
	if err != nil {
		if paseo.NotSent(err) || paseo.Refused(err) {
			cmd.mark.takeBack()
			return leave(skipSend, err)
		}
		return CommandResult{}, nil, "", &mayHaveStartedError{fmt.Errorf("sending the turn to the bot's agent: %w", err)}
	}
	return CommandResult{AgentID: ag.ID, WorkspaceID: cmp.Or(ag.WorkspaceID, workspace), Reused: true}, old.End(), "", nil
}

// botSessionWatch is what the watcher of a turn's agent knows of its session. nil: the server asked for none.
type botSessionWatch struct {
	from  *paseo.Cursor // the end of what the session had before the turn; nil for a new one
	anew  func(ctx context.Context, c *paseo.Client) (string, error)
	agent string // the new agent that took over from one whose session did not go on
	why   string
}

// How many looks at an idle agent (one a second) it has before it is over: messageWait for a resumed session to show the
// turn's message, beginWait for any to do something.
const (
	messageWait = 120
	beginWait   = 10
)

// begun is whether the agent has said or done anything.
func begun(tl paseo.Timeline) bool {
	return slices.ContainsFunc(tl.Entries, func(e paseo.TimelineEntry) bool {
		var it struct {
			Type string `json:"type"`
		}
		return json.Unmarshal(e.Item, &it) == nil && it.Type != "" && it.Type != "user_message"
	})
}

// timeline is what agent's timeline has of the turn, and whether the turn's message is in it: a resumed session is idle
// before it, and its timeline has the turns before.
func (s *botSessionWatch) timeline(ctx context.Context, c *paseo.Client, agent string) (paseo.Timeline, bool, error) {
	if s == nil || s.from == nil {
		tl, err := c.Timeline(ctx, agent, nil)
		return tl, true, err
	}
	tl, err := c.Timeline(ctx, agent, s.from)
	if err != nil {
		return tl, false, err
	}
	if tl.Reset { // counted anew: only this daemon's own turns have an id
		tl.Entries = slices.DeleteFunc(tl.Entries, func(e paseo.TimelineEntry) bool { return e.TurnID == "" })
	}
	return tl, tl.HasMessage(), nil
}

// goesNoFurther is whether a resumed agent that has stopped did nothing in the turn, for its session: it called no
// tool, and errored, never took the message, or its provider refused what the session holds.
func goesNoFurther(tl paseo.Timeline, errored, asked bool) bool {
	last := ""
	for _, e := range tl.Entries {
		var it struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Item, &it) != nil || it.Type == "tool_call" {
			return false
		}
		if it.Type == "assistant_message" {
			last = strings.TrimSpace(it.Text)
		}
	}
	return errored || !asked || strings.HasPrefix(last, "API Error: 400")
}

// startAnew gives the turn to a new agent, once: agent, which goes, did nothing in it. It answers false when agent is to
// be taken as it is.
func (s *botSessionWatch) startAnew(ctx context.Context, c *paseo.Client, turnID, agent string) (string, bool, error) {
	if s == nil || s.from == nil {
		return "", false, nil
	}
	if err := c.ArchiveAgent(ctx, agent); err != nil { // it could still take the turn
		log.Printf("bot turn %s: archiving the agent whose session did not go on: %v", turnID, err)
		return "", false, nil
	}
	s.from, s.why = nil, skipSessionFailed
	log.Printf("bot turn %s starts anew: %s", turnID, s.why)
	id, err := s.anew(ctx, c)
	s.agent = id
	return id, true, err
}

// finish adds what the server is to know of the session of agent ag (nil: not known).
func (s *botSessionWatch) finish(f BotContainerFinish, ag *paseo.Agent) BotContainerFinish {
	if s == nil {
		return f
	}
	out := runner.BotTurnSession{AgentID: s.agent, ResumeFailed: s.why}
	if ag != nil && f.Error == "" {
		out.ID = ag.NativeSessionID()
		out.ContextTokens, out.ContextWindow = tokenCount(ag.LastUsage.ContextTokens), tokenCount(ag.LastUsage.ContextWindow)
	}
	if out != (runner.BotTurnSession{}) {
		f.Session = &out
	}
	return f
}

// tokenCount is a count of tokens as a whole number, 0 (not known) for what cannot be one.
func tokenCount(v float64) int64 {
	if !(v >= 1 && v <= 1e9) {
		return 0
	}
	return int64(v)
}
