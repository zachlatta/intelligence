package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The container runtime (README, Bots: V2 container turns): a bot whose runtime is container runs
// each turn in a fenced V2 run container of its own on one of the account's container hosts
// (host_capacity runtime container or both, with HOST_RUNNER on), from the newest published
// runtime image. The host mints the container's run credential for the turn
// (/api/v2/bot-turns/{id}/credentials), and the gateway token derived from it carries the pdw
// route, which the secret broker limits to PDW's tools API (full write access) and nothing else. The
// container's agent reaches the server only through its agent socket, for its own turn
// (/v2/bot-turns/{id}/...), each call bound to the turn's run credential and container. The
// host reports the agent's final answer (finish); bot_workspace_collect reads /work/bot back and
// removes the container.

// containerStartTTL bounds a container turn's start: an image pull and Paseo's start take longer
// than a host directory's.
const containerStartTTL = 30 * time.Minute

// ContainerLauncher runs a container bot's turn in a V2 run container of its own on a container
// host, through the host's runner (README, Bots, V2 container turns).
type ContainerLauncher struct {
	// TTL is the container's intelligence.expires_at label: at most this long; default 3 hours.
	TTL time.Duration
	// Version is the server's: a host that runs it takes the turn's Claude models
	// (fleet.ContainerClaudeModels). "" sends none.
	Version string
}

// pickContainerHost is the account's available, ready container host for the bot: bot.host when set
// (and a container host), else the first by name.
func pickContainerHost(ctx context.Context, tx pgx.Tx, account int64, pinned string, now time.Time) (string, error) {
	var host string
	err := tx.QueryRow(ctx, `SELECT h.name FROM hosts h
		JOIN host_capacity c ON c.host = h.name AND c.runtime IN ('container', 'both')
		WHERE EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.name AND k.account_id = $1)
		  AND c.lifecycle = 'ready' AND host_availability(h, $3::timestamptz) = 'available'
		  AND ($2 = '' OR h.name = $2)
		ORDER BY h.name LIMIT 1`, account, pinned, now).Scan(&host)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoHost
	}
	return host, err
}

// containerSpec is what the bot's turn container runs: the newest runtime image, the bot's model
// providers and provider (the one its turn runs on, which a model group chooses), and the pdw
// route (every bot gets full PDW access).
func containerSpec(ctx context.Context, tx pgx.Tx, b Bot, provider string, ttl time.Duration) (*hostclient.BotContainerSpec, error) {
	var image string
	err := tx.QueryRow(ctx, `SELECT image_ref FROM runtime_images ORDER BY published_at DESC, digest LIMIT 1`).Scan(&image)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &Error{Status: 409, Msg: "no runtime image is published yet (intelligence runtime-image publish)"}
	}
	if err != nil {
		return nil, err
	}
	s := &hostclient.BotContainerSpec{Image: image, Repo: b.RepoURL, Routes: []string{"pdw"}, TTLSeconds: int64(ttl / time.Second)}
	for _, p := range []string{b.Provider, b.BGProvider, provider} {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(s.Providers, p) {
			s.Providers = append(s.Providers, p)
		}
	}
	return s, nil
}

func (l ContainerLauncher) StartTurn(ctx context.Context, tx pgx.Tx, s StartSpec) (Dispatch, error) {
	host, err := pickContainerHost(ctx, tx, s.Account, s.Bot.Host, s.Now)
	if err != nil {
		return Dispatch{}, err
	}
	ttl := l.TTL
	if ttl <= 0 {
		ttl = 3 * time.Hour
	}
	if err := s.modelOn(ctx, tx, host); err != nil {
		return Dispatch{}, err
	}
	spec, err := containerSpec(ctx, tx, s.Bot, s.Args.Provider, ttl)
	if err != nil {
		return Dispatch{}, err
	}
	spec.Generation = s.Failures
	if spec.ClaudeModels, err = fleet.ContainerClaudeModels(ctx, tx, s.Account, host, l.Version, s.Now); err != nil {
		return Dispatch{}, err
	}
	// Each turn has a container of its own: no warm agent carries over.
	s.Args.ReuseAgentID, s.Args.Container = "", spec
	return enqueueBefore(ctx, tx, host, hostclient.BotTurnStartKind, s.Args, containerStartTTL, s.Before, s.Now)
}

func (ContainerLauncher) CollectWorkspace(ctx context.Context, tx pgx.Tx, s CollectSpec) (Dispatch, error) {
	s.Args.Container = true
	return enqueue(ctx, tx, s.Host, hostclient.BotWorkspaceCollectKind, s.Args, collectTTL, s.Now)
}

// ErrContainerGate: a container bot's routine has nowhere to run a gate command yet.
var ErrContainerGate = &Error{Status: 501, Msg: "a container bot's routine cannot run a gate command yet: remove the gate, or run the bot on paseo"}

func (ContainerLauncher) RunGate(context.Context, pgx.Tx, GateSpec) (Dispatch, error) {
	return Dispatch{}, ErrContainerGate
}

// TurnContainer is the runtime of the account's turn id that host runs and, for a container
// turn, the container its run credential is bound to ("" until the host minted it). A turn
// another host runs is ErrNotFound.
func (s *Store) TurnContainer(ctx context.Context, account int64, host, id string) (runtime, container string, err error) {
	if !uuidRe.MatchString(id) {
		return "", "", ErrNotFound
	}
	err = s.DB.QueryRow(ctx, `SELECT runtime, container_id FROM bot_turns WHERE id = $1 AND account_id = $2 AND host = $3`,
		id, account, host).Scan(&runtime, &container)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return runtime, container, err
}

// BindContainer records the container a container turn's run credential is bound to: the first
// one minted, by the host running the turn. A turn keeps that container.
func (s *Store) BindContainer(ctx context.Context, account int64, host, id, container string) error {
	_, err := s.hostTurn(ctx, account, host, id, func(tx pgx.Tx, t *Turn, _ time.Time) error {
		var runtime, cur string
		if err := tx.QueryRow(ctx, `SELECT runtime, container_id FROM bot_turns WHERE id = $1`, t.ID).Scan(&runtime, &cur); err != nil {
			return err
		}
		switch {
		case runtime != RuntimeContainer:
			return conflict("turn %s does not run in a container", t.ID)
		case cur != "" && cur != container:
			return conflict("turn %s already runs in container %s", t.ID, cur)
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET container_id = $2 WHERE id = $1`, t.ID, container)
		return err
	})
	return err
}

// FinishContainer ends the container turn host is running once its agent finished.
func (s *Store) FinishContainer(ctx context.Context, account int64, host, turnID, answer, errText string) (Turn, error) {
	return s.FinishContainerTurn(ctx, account, host, turnID, hostclient.BotContainerFinish{
		Answer: answer,
		Error:  errText,
	})
}

// FinishContainerTurn ends the container turn host is running once its agent finished: finish.Error
// fails it; else its final text after the turn's last `bot reply` is posted as the bot's reply
// unless already posted or quiet (HEARTBEAT_OK / NO_REPLY) or a reflection's, which is only its
// summary, and the turn succeeds — unless the answer is a provider/API error, which fails the turn and retries it once. When finish.HasReplyMeta
// is true, the server matches the host's reply-call counts against the turn's recorded replies and
// fails safe (posts nothing extra) if a recorded reply cannot be placed in the timeline. If the
// turn already ended itself with `intelligence bot done`, FinishContainerTurn still posts any
// trailing final answer while unsettled and is an idempotent no-op once settled.
func (s *Store) FinishContainerTurn(ctx context.Context, account int64, host, turnID string, finish hostclient.BotContainerFinish) (Turn, error) {
	errText := strings.TrimSpace(finish.Error)
	clipAnswer := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) > maxMessageBytes {
			return strings.ToValidUTF8(s[:maxMessageBytes-len("\n[cut]")], "") + "\n[cut]"
		}
		return s
	}
	rawAnswer := clipAnswer(finish.Answer)
	afterProven := clipAnswer(finish.AnswerAfterProven)
	afterBoundary := clipAnswer(finish.AnswerAfterBoundary)
	var providerErr bool
	var nonProviderFail bool
	var alreadyDone bool
	var pushes []pending
	out, err := s.moveTurn(ctx, account, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		providerErr = false
		nonProviderFail = false
		alreadyDone = false
		pushes = nil
		if host == "" || t.Host != host {
			return ErrNotFound
		}
		switch t.Status {
		case TurnStarting:
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'running', running_at = $2 WHERE id = $1`, t.ID, now); err != nil {
				return err
			}
			t.Status = TurnRunning
		case TurnRunning:
		case TurnSucceeded:
			alreadyDone = true
			var settled *time.Time
			if err := tx.QueryRow(ctx, `SELECT settled_at FROM bot_turns WHERE id = $1`, t.ID).Scan(&settled); err != nil {
				return err
			}
			if settled != nil {
				return nil // already settled: idempotent no-op
			}
		default:
			return conflict("turn %s is %s: a host acts only for a turn it is running", t.ID, t.Status)
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET idle_since = coalesce(idle_since, $2) WHERE id = $1`, t.ID, now); err != nil {
			return err
		}
		if errText != "" && errText != hostclient.BotAgentErrored {
			if alreadyDone {
				return nil // the turn already succeeded via `bot done`
			}
			nonProviderFail = true
			return nil
		}
		if msg, ok := DetectProviderError(t.Provider, rawAnswer); ok {
			providerErr = true
			_, p, err := providerErrorFailedTx(ctx, tx, account, *t, msg, now)
			pushes = addPending(pushes, p)
			return err
		}
		if errText != "" {
			if alreadyDone {
				return nil
			}
			nonProviderFail = true
			return nil
		}
		answer := rawAnswer
		if t.Replied && finish.HasReplyMeta {
			recordedIDs, err := turnPostedReplyIDsTx(ctx, tx, t.ID)
			if err != nil {
				return err
			}
			matched := 0
			seen := map[int64]bool{}
			for _, id := range finish.ProvenReplyIDs {
				if recordedIDs[id] && !seen[id] {
					seen[id] = true
					matched++
				}
			}
			remaining := len(recordedIDs) - matched
			switch {
			case len(recordedIDs) == 0:
				answer = rawAnswer
			case remaining == 0:
				answer = afterProven
			case finish.ExitCodeReplyCalls >= remaining || finish.HasExitCodeLoop:
				answer = afterBoundary
			default:
				// Fail safe: at least one recorded reply cannot be placed unambiguously in the
				// container timeline, so never risk posting text written before that reply.
				answer = ""
			}
		}
		if !needsFinalCheck(*t) || answer == "" {
			return nil
		}
		if t.Kind == KindReflect {
			if alreadyDone { // one that ended itself has no more to say
				return nil
			}
			outcome, err := keepReflectionTx(ctx, tx, *t, answer)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE bot_turns SET outcome = $2 WHERE id = $1`, t.ID, outcome)
			return err
		}
		if t.Replied {
			if isQuiet(answer) {
				return nil
			}
			dup, err := alreadyPostedInTurnTx(ctx, tx, t.ID, answer)
			if err != nil || dup {
				return err
			}
		} else {
			quiet, err := keepsQuietTx(ctx, tx, *t, answer)
			if err != nil {
				return err
			}
			if quiet && t.Kind == KindComms && t.Outcome == "replied" { // it has said it in its topic
				return nil
			}
			if quiet {
				_, err := tx.Exec(ctx, `UPDATE bot_turns SET outcome = 'no_change' WHERE id = $1`, t.ID)
				return err
			}
			if t.Kind == KindComms {
				return finalAnswerInTopicTx(ctx, tx, account, *t, answer, now)
			}
		}
		a := turnActor(*t)
		if _, err := tx.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, created_at)
			VALUES ($1, $2, $3, 'bot', $4, $5, $6, $7, $8)`, account, t.BotID, t.ThreadID, a.Origin, a.Name, answer, t.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, t.ThreadID, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET replied = true, outcome = 'replied' WHERE id = $1`, t.ID)
		return err
	})
	if err != nil {
		return Turn{}, err
	}
	if providerErr {
		s.sendPushes(ctx, pushes)
		return out, nil
	}
	if nonProviderFail {
		return s.Fail(ctx, account, host, turnID, errText)
	}
	if alreadyDone {
		return out, nil
	}
	t, err := s.Done(ctx, account, host, turnID, "")
	if err != nil {
		return Turn{}, fmt.Errorf("ending the turn: %w", err)
	}
	return t, nil
}
