package bot

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// A channel_post proposal: a message for a topic of Channels that an agent wrote and the owner approves. It is
// posted as the owner's own message is (postTopicTx), and names its proposal (comms_messages.proposal_id).

// ProposedPost is the payload of a channel_post proposal: a new topic by Channel and Topic, or a reply in TopicID.
type ProposedPost struct {
	Channel string `json:"channel,omitempty"`
	Topic   string `json:"topic,omitempty"`
	Title   string `json:"title,omitempty"` // another name for topic
	TopicID string `json:"topicId,omitempty"`
	Text    string `json:"text"`
	Refs    []Ref  `json:"refs,omitempty"`
	Owner   string `json:"owner,omitempty"` // the slug of the bot that is to carry the topic
}

// PostRef is a reference of a proposed post, with what it named when it was proposed.
type PostRef struct {
	Ref
	Title string `json:"title,omitempty"`
	Link  string `json:"link,omitempty"`
}

// PostSnapshot is a proposed post as its owner reviews it (workflow_proposals.proposed_state): what is said and
// where, and what posting it would do, as things stood when it was proposed or last edited.
type PostSnapshot struct {
	Channel     string    `json:"channel"` // its slug
	ChannelName string    `json:"channelName"`
	TopicID     string    `json:"topicId,omitempty"` // "" for a new topic
	Topic       string    `json:"topic"`             // its title
	TopicStatus string    `json:"topicStatus,omitempty"`
	Text        string    `json:"text"`
	Refs        []PostRef `json:"refs"`
	Owner       string    `json:"owner,omitempty"`
	Wakes       []string  `json:"wakes"`             // slugs of the bots that answer
	Carrier     bool      `json:"carrier,omitempty"` // it mentions none: Wakes is who carries the topic or wrote there last
	Tells       []string  `json:"tells"`             // and of those only told
	NotWoken    []Wake    `json:"notWoken"`          // mentioned, but would not answer now
	Unknown     []string  `json:"unknown"`           // @names that are no bot
	Effects     []string  `json:"effects"`           // all that in plain words, as every review shows it
}

// effects says in plain words what approving the post does, for its owner.
func (p PostSnapshot) effects() []string {
	at := func(slugs []string) string { return "@" + strings.Join(slugs, ", @") }
	var out []string
	switch {
	case len(p.Wakes) > 0 && p.Carrier && p.TopicStatus == TopicWaitingOwner:
		out = append(out, "Mentions no bot, so who waits there for your answer goes on: now "+at(p.Wakes)+".")
	case len(p.Wakes) > 0 && p.Carrier:
		out = append(out, "Mentions no bot, so the one that carries the topic or wrote there last answers: now "+at(p.Wakes)+".")
	case len(p.Wakes) > 0:
		out = append(out, "Wakes "+at(p.Wakes)+" to answer.")
	default:
		out = append(out, "Wakes no bot.")
	}
	if len(p.Tells) > 0 {
		out = append(out, "Tells "+at(p.Tells)+" without waking.")
	}
	for _, w := range p.NotWoken {
		out = append(out, "Does not wake @"+w.Bot+": "+w.Reason+".")
	}
	if len(p.Unknown) > 0 {
		out = append(out, "Names no bot of yours: "+at(p.Unknown)+".")
	}
	if p.Owner != "" {
		out = append(out, "@"+p.Owner+" will carry the topic.")
	}
	switch p.TopicStatus {
	case TopicResolved:
		out = append(out, "Opens the topic again, which is resolved.")
	case TopicWaitingOwner:
		out = append(out, "Counts as your answer to what the topic asks you.")
	}
	return out
}

// PostOutcome is what an approved post did (workflow_proposals.after_state).
type PostOutcome struct {
	Channel   string   `json:"channel"`
	TopicID   string   `json:"topicId"`
	Topic     string   `json:"topic"`
	MessageID int64    `json:"messageId"`
	Link      string   `json:"link"`
	Wakes     []Wake   `json:"wakes"`
	Notice    string   `json:"notice,omitempty"`
	Unknown   []string `json:"unknown,omitempty"`
}

var _ workflow.PostProposalHandler = (*Store)(nil)

var errOnlyTried = errors.New("only tried")

// PreparePostTx checks the payload of a channel_post proposal and is what its owner reviews.
func (s *Store) PreparePostTx(ctx context.Context, tx pgx.Tx, account int64, raw json.RawMessage) ([]byte, error) {
	var p ProposedPost
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, toWorkflowErr(bad("post: %s", strings.TrimPrefix(err.Error(), "json: ")))
	}
	if p.Topic != "" && p.Title != "" {
		return nil, toWorkflowErr(bad("post takes topic or title, which are the same, not both"))
	}
	p.Topic, p.TopicID = cmp.Or(strings.TrimSpace(p.Topic), strings.TrimSpace(p.Title)), strings.ToLower(strings.TrimSpace(p.TopicID))
	snap, err := s.preparePostTx(ctx, tx, account, p)
	if err != nil {
		return nil, toWorkflowErr(err)
	}
	return json.Marshal(snap)
}

// RevisePostTx is the proposed post with the owner's edit, checked again. A reply keeps its topic.
func (s *Store) RevisePostTx(ctx context.Context, tx pgx.Tx, account int64, proposed []byte, edit workflow.PostEdit) ([]byte, error) {
	var was PostSnapshot
	if err := json.Unmarshal(proposed, &was); err != nil {
		return nil, err
	}
	p := ProposedPost{Channel: was.Channel, Topic: was.Topic, Text: edit.Text, Owner: was.Owner}
	for _, r := range was.Refs {
		p.Refs = append(p.Refs, r.Ref)
	}
	if was.TopicID != "" {
		if edit.Channel != "" || edit.Topic != "" {
			return nil, toWorkflowErr(bad("a reply stays in its topic: only its text can be edited"))
		}
		p.TopicID, p.Topic = was.TopicID, ""
	} else {
		p.Channel, p.Topic = cmp.Or(strings.TrimSpace(edit.Channel), p.Channel), cmp.Or(strings.TrimSpace(edit.Topic), p.Topic)
	}
	snap, err := s.preparePostTx(ctx, tx, account, p)
	if err != nil {
		return nil, toWorkflowErr(err)
	}
	return json.Marshal(snap)
}

func (s *Store) preparePostTx(ctx context.Context, tx pgx.Tx, account int64, p ProposedPost) (PostSnapshot, error) {
	post := CommsPost{Channel: p.Channel, Topic: p.Topic, Text: p.Text, Refs: p.Refs, Owner: p.Owner}
	snap := PostSnapshot{TopicID: p.TopicID, Text: hidePairing(strings.TrimSpace(p.Text)), Refs: []PostRef{}, Wakes: []string{}, Tells: []string{}, NotWoken: []Wake{}, Unknown: []string{}}
	switch {
	case p.TopicID != "" && p.Topic != "":
		return snap, bad("post takes topicId, to reply in a topic, or channel and topic, to start one: not both")
	case p.TopicID != "" && !uuidRe.MatchString(p.TopicID):
		return snap, bad("post.topicId must be a topic's id (comms_topics.id)")
	case p.TopicID != "":
		post.Topic = p.TopicID
	case p.Topic == "" || strings.TrimSpace(p.Channel) == "":
		return snap, bad("post needs channel and topic (the new topic's title), or topicId to reply in a topic")
	case uuidRe.MatchString(p.Topic):
		return snap, bad("post.topic is the title of a new topic: to reply in one there is, give its id as post.topicId")
	}
	now := s.now()
	if err := ensureCommsTx(ctx, tx, account, now); err != nil {
		return snap, err
	}
	if p.TopicID != "" {
		if err := tx.QueryRow(ctx, `SELECT status FROM comms_topics WHERE id = $1::uuid AND account_id = $2`, p.TopicID, account).Scan(&snap.TopicStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return snap, bad("no topic %s in this account's Channels", p.TopicID)
			}
			return snap, err
		}
	} else if err := noOpenTopicTx(ctx, tx, account, p); err != nil {
		return snap, err
	}
	// Post it and take it back: the owner reviews what posting does by the very rules it is posted by.
	var out CommsPosted
	err := pgx.BeginFunc(ctx, tx, func(try pgx.Tx) error {
		var err error
		if out, err = postTopicTx(ctx, try, account, commsSender{actor: Actor{Name: "account:owner"}}, post, now); err != nil {
			return err
		}
		if err := try.QueryRow(ctx, `SELECT c.name FROM comms_topics t JOIN comms_channels c ON c.id = t.channel_id WHERE t.id = $1::uuid`, out.Topic.ID).Scan(&snap.ChannelName); err != nil {
			return err
		}
		return errOnlyTried
	})
	if !errors.Is(err, errOnlyTried) {
		if e := (*Error)(nil); errors.As(err, &e) && e.Status == 404 { // else the answer would not say what is missing
			return snap, bad("%s", e.Msg)
		}
		return snap, err
	}
	snap.Channel, snap.Topic, snap.Owner = out.Topic.Channel, out.Topic.Title, strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p.Owner)), "@")
	snap.Carrier = len(out.Message.Mentions) == 0 && len(out.Wakes) > 0
	snap.Tells = append(snap.Tells, out.Message.Silent...)
	snap.Unknown = append(snap.Unknown, out.Unknown...)
	for _, w := range out.Wakes {
		if w.Status == WakeRefused {
			snap.NotWoken = append(snap.NotWoken, Wake{Bot: w.Bot, Status: w.Status, Reason: w.Reason})
		} else {
			snap.Wakes = append(snap.Wakes, w.Bot)
		}
	}
	for _, r := range out.Message.Refs {
		if !r.Verified {
			return snap, bad("ref %s:%s names nothing in this account", r.Kind, cmp.Or(r.ID, r.Bot+"/"+r.Path))
		}
		snap.Refs = append(snap.Refs, PostRef{Ref: r.Ref, Title: r.Title, Link: r.Link})
	}
	snap.Effects = snap.effects()
	return snap, nil
}

// noOpenTopicTx refuses a new topic whose title an open one of its channel has, which the post would join.
func noOpenTopicTx(ctx context.Context, tx pgx.Tx, account int64, p ProposedPost) error {
	title, err := oneLine("topic", p.Topic, maxTitleRunes, true)
	if err != nil {
		return err
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT t.id::text FROM comms_topics t JOIN comms_channels c ON c.id = t.channel_id
		WHERE c.account_id = $1 AND c.slug = $2 AND lower(t.title) = lower($3) AND t.status <> 'resolved' ORDER BY t.last_message_at DESC LIMIT 1`,
		account, strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p.Channel)), "#"), title).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return conflict("the topic %q is open already: propose a reply there, with post.topicId %s", title, id)
}

// ApplyPostTx posts the approved proposal id, once, as its owner's message. stale: what it was reviewed for no longer
// holds, and nothing is posted.
func (s *Store) ApplyPostTx(ctx context.Context, tx pgx.Tx, account int64, id, actorName string, proposed []byte) (after []byte, stale bool, err error) {
	var p PostSnapshot
	if err := json.Unmarshal(proposed, &p); err != nil {
		return nil, false, err
	}
	// held first, so that what is fresh here is still so when it is posted
	lock, args := `SELECT 1 FROM comms_channels WHERE account_id = $1 AND slug = $2 FOR NO KEY UPDATE`, []any{account, p.Channel}
	if p.TopicID != "" {
		lock, args = `SELECT 1 FROM comms_topics WHERE account_id = $1 AND id = $2::uuid FOR NO KEY UPDATE`, []any{account, p.TopicID}
	}
	if _, err := tx.Exec(ctx, lock, args...); err != nil {
		return nil, false, err
	}
	var fresh bool
	if err := tx.QueryRow(ctx, `SELECT channel_post_fresh($1, $2::jsonb)`, account, proposed).Scan(&fresh); err != nil {
		return nil, false, err
	}
	if !fresh {
		return nil, true, nil
	}
	post := CommsPost{Channel: p.Channel, Topic: cmp.Or(p.TopicID, p.Topic), Text: p.Text, Owner: p.Owner}
	for _, r := range p.Refs {
		post.Refs = append(post.Refs, r.Ref)
	}
	out, err := postTopicTx(ctx, tx, account, commsSender{actor: Actor{Name: actorName}, proposal: id}, post, s.now())
	if err != nil {
		if isUnique(err, "comms_messages_proposal") {
			err = conflict("this proposal was posted already")
		}
		return nil, false, toWorkflowErr(err)
	}
	after, err = json.Marshal(PostOutcome{Channel: out.Topic.Channel, TopicID: out.Topic.ID, Topic: out.Topic.Title, MessageID: out.Message.ID,
		Link: "/bots/channels/" + out.Topic.Channel + "/" + out.Topic.ID, Wakes: out.Wakes, Notice: out.Notice, Unknown: out.Unknown})
	return after, false, err
}
