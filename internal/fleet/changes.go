package fleet

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// channel is the Postgres NOTIFY channel the registry announces its changes on. A payload is a
// topic: what changed, for whoever waits on it.
const channel = "fleet"

// CommandsTopic: a command was queued for host.
func CommandsTopic(host string) string { return "commands:" + host }

// CommandTopic: the command with id changed (a host's update, or its expiry).
func CommandTopic(id string) string { return "command:" + id }

// StreamTopic: a stream attached for host, so any other stream it had is over.
func StreamTopic(host string) string { return "stream:" + host }

// BotPostsTopic: a bot's post to the owner closed as the request it is about was settled (a trigger of the
// migration bot_post_about_a_request).
func BotPostsTopic() string { return "botposts" }

// Changes wakes the server's waiters when the fleet changes, whichever server instance changed
// it: the registry announces each change with a Postgres NOTIFY, and Run listens on one
// connection. Waking says only "look again": the state itself is in the tables.
type Changes struct {
	p     *pgxpool.Pool
	retry time.Duration

	mu         sync.Mutex
	subs       map[string]map[chan struct{}]struct{}
	prefixSubs map[string]map[chan struct{}]struct{}
	ready      chan struct{} // closed once Run first listens
	once       sync.Once
}

// NewChanges follows the changes announced in p's database.
func NewChanges(p *pgxpool.Pool) *Changes {
	return &Changes{
		p:          p,
		retry:      time.Second,
		subs:       map[string]map[chan struct{}]struct{}{},
		prefixSubs: map[string]map[chan struct{}]struct{}{},
		ready:      make(chan struct{}),
	}
}

// Subscribe wakes the returned channel (coalesced: one pending wake at most) after each change
// to topic, until stop. Subscribe before reading the state it guards, so no change between the
// read and the wait is missed.
func (c *Changes) Subscribe(topic string) (wake <-chan struct{}, stop func()) {
	return c.SubscribeMulti([]string{topic}, nil)
}

// SubscribePrefix wakes the returned channel after each change to any topic beginning with prefix.
func (c *Changes) SubscribePrefix(prefix string) (wake <-chan struct{}, stop func()) {
	return c.SubscribeMulti(nil, []string{prefix})
}

// SubscribeMulti wakes a single coalesced channel whenever any exact topic in topics or any
// topic matching a prefix in prefixes is announced.
func (c *Changes) SubscribeMulti(topics, prefixes []string) (wake <-chan struct{}, stop func()) {
	ch := make(chan struct{}, 1)
	c.mu.Lock()
	if c.subs == nil {
		c.subs = map[string]map[chan struct{}]struct{}{}
	}
	if c.prefixSubs == nil {
		c.prefixSubs = map[string]map[chan struct{}]struct{}{}
	}
	for _, topic := range topics {
		if c.subs[topic] == nil {
			c.subs[topic] = map[chan struct{}]struct{}{}
		}
		c.subs[topic][ch] = struct{}{}
	}
	for _, prefix := range prefixes {
		if c.prefixSubs[prefix] == nil {
			c.prefixSubs[prefix] = map[chan struct{}]struct{}{}
		}
		c.prefixSubs[prefix][ch] = struct{}{}
	}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, topic := range topics {
			delete(c.subs[topic], ch)
			if len(c.subs[topic]) == 0 {
				delete(c.subs, topic)
			}
		}
		for _, prefix := range prefixes {
			delete(c.prefixSubs[prefix], ch)
			if len(c.prefixSubs[prefix]) == 0 {
				delete(c.prefixSubs, prefix)
			}
		}
	}
}

// Ready waits until Run listens (or ctx ends): from then on no announced change is missed.
func (c *Changes) Ready(ctx context.Context) {
	select {
	case <-c.ready:
	case <-ctx.Done():
	}
}

// Run listens until ctx ends, connecting again when the connection drops. Every subscriber is
// woken each time it starts listening, as anything announced while it was not is lost.
func (c *Changes) Run(ctx context.Context) {
	lastErr := ""
	for ctx.Err() == nil {
		err := c.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		if msg := err.Error(); msg != lastErr {
			log.Printf("listening for fleet changes: %v", err)
			lastErr = msg
		}
		select {
		case <-ctx.Done():
		case <-time.After(c.retry):
		}
	}
}

func (c *Changes) listen(ctx context.Context) error {
	// A connection of its own, with the pool's settings: taking one of the pool's would leave the
	// pool a cold backend to replace its warm one with.
	conn, err := pgx.ConnectConfig(ctx, c.p.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return err
	}
	c.wakeAll() // before Ready returns, so a waiter that drains after Ready sees only new changes
	c.once.Do(func() { close(c.ready) })
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		c.wake(n.Payload)
	}
}

func (c *Changes) wake(topic string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ch := range c.subs[topic] {
		signal(ch)
	}
	for prefix, subs := range c.prefixSubs {
		if strings.HasPrefix(topic, prefix) {
			for ch := range subs {
				signal(ch)
			}
		}
	}
}

func (c *Changes) wakeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, subs := range c.subs {
		for ch := range subs {
			signal(ch)
		}
	}
	for _, subs := range c.prefixSubs {
		for ch := range subs {
			signal(ch)
		}
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// notifySQL announces a topic; run it in the transaction that makes the change, so the wake
// comes after the change commits and never without it.
const notifySQL = "SELECT pg_notify('" + channel + "', $1)"

// NotifySQL announces a topic ($1), for changes made outside the registry.
const NotifySQL = notifySQL

// EnrollmentTopic: the host enrollment with id was claimed.
func EnrollmentTopic(id string) string { return "enrollment:" + id }

// WorkflowTopic: workflow id changed (definition updated, deleted, or a run changed).
func WorkflowTopic(id string) string { return "wf:" + id }

// WorkflowRunTopic: workflow run id changed (event, status, step, activity, or agents).
func WorkflowRunTopic(id string) string { return "wfrun:" + id }

// WorkflowMapTopic: a run, a proposal or a dependency between them changed, in any account, so
// the workflow map (workflow_graph_nodes, workflow_graph_edges) may have too. Database triggers
// announce it (migration 20261210T0250_workflow_map_notify).
func WorkflowMapTopic() string { return "wfmap" }

// WorkflowKeyTopic: workflow API key id was revoked.
func WorkflowKeyTopic(id string) string { return "wfkey:" + id }

// TranscriptTopic: agent's transcript on host received new or updated entries.
func TranscriptTopic(host, agentID string) string { return "transcript:" + host + ":" + agentID }

// AgentsTopic: host's report was stored, so its agents' statuses may have changed.
func AgentsTopic(host string) string { return "agents:" + host }

// HostResourcesTopic: host's resource report (minutes, filesystems, agents, OOMs) was stored.
func HostResourcesTopic(host string) string { return "hostres:" + host }

// NotificationsTopic: a new notification event was recorded for accountID.
func NotificationsTopic(accountID int64) string { return fmt.Sprintf("notif:%d", accountID) }

// BotTopic: bot id changed: a message was posted, a turn was queued or moved, a file or routine
// changed. Live bot streams and the bot execution engine wake on it.
func BotTopic(id string) string { return "bot:" + id }

// BotsTopic: any bot of accountID changed (as BotTopic), so a watcher of every bot wakes once.
func BotsTopic(accountID int64) string { return fmt.Sprintf("bots:%d", accountID) }

// DevboxTopic: a burst devbox proposal or instance changed for accountID.
func DevboxTopic(accountID int64) string { return fmt.Sprintf("devbox:%d", accountID) }

// SchedulerTopic: container pool placement state changed.
func SchedulerTopic() string { return "scheduler" }

// SchedulerPoolTopic: container pool placement state changed for accountID's pool.
func SchedulerPoolTopic(accountID int64, pool string) string {
	return fmt.Sprintf("scheduler:%d:%s", accountID, pool)
}

// QueueTopic: V1 workflow queue state changed (run enqueued, finished, or capacity freed).
func QueueTopic() string { return "wfqueue" }

// LandingPlacesTopic: a V1 run's landing place eligibility or status changed.
func LandingPlacesTopic() string { return "landing_places" }

// InterruptionsTopic: an agent interruption or host login state changed.
func InterruptionsTopic() string { return "interruptions" }

// StartRetriesTopic: a workflow run's startup command or retry readiness changed.
func StartRetriesTopic() string { return "start_retries" }
