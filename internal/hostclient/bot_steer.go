package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Steering a container bot's turn at work (docs/bots.md, V2 container turns): a send_message with BotTurnID goes to the
// agent in the turn's container. The turn's watcher says when that agent is done, so the two take turns: a message is
// accepted before the watcher decides, which then waits for what the agent makes of it, or it is refused with
// NotDelivered, and the server queues it a turn of its own.

// liveBotTurn is a container turn that is watched. Whoever holds it has the rest to themselves.
type liveBotTurn struct {
	held   chan struct{}
	agent  string // the turn's agent now, which a new one may have taken over from (botSessionWatch.startAnew)
	over   bool   // the turn has ended, or its container is gone
	steers []botSteer
}

// botSteer is a message that an agent of the turn accepted.
type botSteer struct {
	command, text string
	agent         string // who has it
	id            string // under which id it is in that agent's timeline
}

func newLiveBotTurn(agent string) *liveBotTurn {
	return &liveBotTurn{held: make(chan struct{}, 1), agent: agent}
}

func (l *liveBotTurn) hold(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case l.held <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (l *liveBotTurn) release() { <-l.held }

// end has no more steers taken. One under way ends by its command's expiry.
func (l *liveBotTurn) end() {
	l.held <- struct{}{}
	l.over = true
	l.release()
}

// taken are the commands whose messages the turn's agent got.
func (l *liveBotTurn) taken() (ids []string) {
	for _, s := range l.steers {
		ids = append(ids, s.command)
	}
	return ids
}

// passOn gives a new agent that took over the turn what was steered into the one before it. It answers false when that
// is still to be done.
func (l *liveBotTurn) passOn(ctx context.Context, rc RunContainers, turn string) bool {
	for i := range l.steers {
		s := &l.steers[i]
		if s.agent == l.agent {
			continue
		}
		id := s.command + ":" + l.agent
		ctx, cancel := context.WithTimeout(ctx, steerPassOn)
		_, err := steerOnce(ctx, rc, turn, l.agent, s.text, id)
		cancel()
		if err != nil {
			return false
		}
		s.agent, s.id = l.agent, id
	}
	return true
}

// looks is how many looks in a row at an idle agent it takes to believe that it is done, once something was steered into
// it. What follows the message in its timeline does not tell that the agent took it up: it may be the end of what the agent
// was at, before it rests a moment and begins on the message in a turn of its own.
func (l *liveBotTurn) looks(entries []paseo.TimelineEntry) int {
	if len(l.steers) == 0 {
		return 0
	}
	for _, s := range l.steers {
		if !hasSteer(entries, s.id) {
			return messageWait
		}
	}
	return beginWait
}

func (l *liveBotTurn) isSteer(e paseo.TimelineEntry) bool {
	id, message := messageID(e)
	return message && slices.ContainsFunc(l.steers, func(s botSteer) bool { return s.id == id })
}

// summary is SummarizeBotTurn for a turn that messages were steered into: they take back nothing the agent said before.
func (l *liveBotTurn) summary(entries []paseo.TimelineEntry, turnID string) BotContainerFinish {
	return summarizeBotTurn(l.whole(entries), turnID, false, l.isSteer)
}

// whole is entries with each text that a steered message fell into made whole again, in the entry that ends it.
func (l *liveBotTurn) whole(entries []paseo.TimelineEntry) []paseo.TimelineEntry {
	entries = slices.Clone(entries)
	last := -1 // the text that only steered messages have followed
	for i, e := range entries {
		if l.isSteer(e) {
			continue
		}
		text, said := agentText(e)
		if !said {
			last = -1
			continue
		}
		if last >= 0 && last < i-1 && entries[last].TurnID == e.TurnID {
			if before, _ := agentText(entries[last]); goesOn(before, text) {
				entries[i].Item, _ = json.Marshal(map[string]string{"type": "assistant_message", "text": before + text})
			}
		}
		last = i
	}
	return entries
}

func agentText(e paseo.TimelineEntry) (text string, said bool) {
	var it struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	return it.Text, json.Unmarshal(e.Item, &it) == nil && it.Type == "assistant_message"
}

// goesOn is whether after is the rest of the text before, cut in the middle, and not a text of its own.
func goesOn(before, after string) bool {
	end, _ := utf8.DecodeLastRuneInString(before)
	start, _ := utf8.DecodeRuneInString(after)
	if word := strings.TrimSpace(after); strings.HasPrefix(word, "NO_REPLY") || strings.HasPrefix(word, "HEARTBEAT_OK") {
		return false // the agent's word that it says no more
	}
	return before != "" && after != "" &&
		(unicode.IsSpace(end) || unicode.IsSpace(start) || unicode.IsLower(start) || unicode.IsLetter(end) || unicode.IsDigit(end) || strings.ContainsRune(",;(-", end))
}

// messageID is the id that a message to the agent was sent with; message is false for any other entry.
func messageID(e paseo.TimelineEntry) (id string, message bool) {
	var it struct {
		Type string `json:"type"`
		ID   string `json:"clientMessageId"`
	}
	return it.ID, json.Unmarshal(e.Item, &it) == nil && it.Type == "user_message"
}

func hasSteer(entries []paseo.TimelineEntry, id string) bool {
	return slices.ContainsFunc(entries, func(e paseo.TimelineEntry) bool {
		got, message := messageID(e)
		return message && got == id
	})
}

const (
	steerReport = 5 * time.Second        // what a steer leaves of its command's life for its result to reach the server
	steerAgain  = 250 * time.Millisecond // between looks whether a message whose send broke off arrived
	steerPassOn = 15 * time.Second
)

// steerDeadline is when cmd must have been answered: the server queues its message a turn once it expires. By the
// server's clock when it is known, as the host's own may be off.
func steerDeadline(cmd Command) time.Time {
	if cmd.ExpiresAt.IsZero() {
		return time.Now().Add(time.Minute)
	}
	by := cmd.ExpiresAt
	if !cmd.ServerTime.IsZero() {
		by = cmd.received.Add(cmd.ExpiresAt.Sub(cmd.ServerTime))
	}
	return by.Add(-steerReport)
}

// steerBotContainer sends a's text to the agent at work on container turn a.BotTurnID, or says that it did not.
func (w *Watcher) steerBotContainer(ctx context.Context, cmd Command, a AgentArgs) (CommandResult, error) {
	res := CommandResult{AgentID: a.AgentID}
	refuse := func(stage, why string) (CommandResult, error) {
		res.NotDelivered, res.FailureStage = true, stage
		return res, errors.New(why)
	}
	v, ok := w.botLive.Load(a.BotTurnID)
	if !ok || w.RunContainers == nil {
		return refuse("find_turn", "the turn is not at work on this host")
	}
	live := v.(*liveBotTurn)
	ctx, cancel := context.WithDeadline(ctx, steerDeadline(cmd))
	defer cancel()
	if !live.hold(ctx) {
		return refuse("find_turn", "the turn could not be reached in time")
	}
	defer live.release()
	if live.over {
		return refuse("find_turn", "the turn has ended")
	}
	res.AgentID = live.agent
	if slices.Contains(live.taken(), cmd.ID) {
		return res, nil
	}
	c, err := w.RunContainers.Paseo(ctx, a.BotTurnID)
	if err != nil {
		return refuse("connect", "the turn's Paseo daemon: "+err.Error())
	}
	ag, err := c.InspectAgent(ctx, live.agent)
	switch {
	case err != nil:
		return refuse("inspect_agent", err.Error())
	case ag == nil || !ag.ArchivedAt.IsZero():
		return refuse("inspect_agent", "the turn's agent is gone")
	case ag.Status == "error" || ag.Status == "closed":
		return refuse("inspect_agent", "the turn's agent is "+ag.Status)
	case a.OnlyIfRunning && ag.Status != "running":
		return refuse("inspect_agent", "the turn's agent is not at work")
	}
	sent, err := steerOnce(ctx, w.RunContainers, a.BotTurnID, live.agent, a.Text, cmd.ID)
	switch {
	case err != nil && !sent:
		return refuse("send_message", err.Error())
	case err != nil: // unknown to the end: a daemon that answered nothing for so long. It fails, and so gets a turn of its own.
		res.FailureStage = "send_message"
		return res, err
	}
	live.steers = append(live.steers, botSteer{command: cmd.ID, text: a.Text, agent: live.agent, id: cmd.ID})
	return res, nil
}

// steerOnce sends agent text under id once. When the connection breaks off, the agent's timeline tells whether it arrived,
// else it is sent again under the same id, which the daemon takes once. With an error, sent is whether it may have arrived.
func steerOnce(ctx context.Context, rc RunContainers, turn, agent, text, id string) (sent bool, err error) {
	for {
		c, err := rc.Paseo(ctx, turn)
		if errors.Is(err, runner.ErrNoRun) {
			return false, err // its container is gone, and the agent with it
		}
		if err == nil && sent {
			var tl paseo.Timeline
			if tl, err = c.Timeline(ctx, agent, nil); err == nil && hasSteer(tl.Entries, id) {
				return true, nil
			}
		}
		if err == nil {
			err = c.SendMessage(ctx, agent, text, id, paseo.Steer)
			if err == nil {
				return true, nil
			}
			if paseo.Refused(err) {
				return false, err
			}
			sent = sent || !paseo.NotSent(err)
		}
		if !sent {
			return false, err
		}
		select {
		case <-ctx.Done():
			return true, err
		case <-time.After(steerAgain):
		}
	}
}
