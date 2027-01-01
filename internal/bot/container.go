package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runcreds"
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
// (and a container host), else prefer when it is one of them, else the first by name; only one that may
// run bots.
func pickContainerHost(ctx context.Context, tx pgx.Tx, account int64, pinned, prefer string, now time.Time) (string, error) {
	var host string
	err := tx.QueryRow(ctx, `SELECT h.name FROM hosts h
		JOIN host_capacity c ON c.host = h.name AND c.runtime IN ('container', 'both')
		WHERE EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.name AND k.account_id = $1)
		  AND c.lifecycle = 'ready' AND host_availability(h, $3::timestamptz) = 'available' AND h.bot_turns_allowed
		  AND ($2 = '' OR h.name = $2)
		ORDER BY h.name = $4 DESC, h.name LIMIT 1`, account, pinned, now, prefer).Scan(&host)
	if errors.Is(err, pgx.ErrNoRows) {
		if pinned != "" {
			ok, err := mayRunBots(ctx, tx, pinned)
			if err == nil && !ok {
				err = noHost(notAllowed(pinned))
			}
			return "", cmp.Or(err, error(ErrNoHost))
		}
		return "", noHostUp(ctx, tx, account, now)
	}
	return host, err
}

func newestImage(ctx context.Context, tx pgx.Tx) (string, error) {
	var image string
	err := tx.QueryRow(ctx, `SELECT ref FROM images WHERE kind = 'runtime' ORDER BY published_at DESC, id LIMIT 1`).Scan(&image)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &Error{Status: 409, Msg: "no runtime image is published yet (intelligence runtime-image publish)"}
	}
	return image, err
}

// containerSpec is what the bot's turn container runs: the newest runtime image, the bot's model
// providers and provider (the one its turn runs on, which a model group chooses), and the pdw
// route (every bot gets full PDW access).
func containerSpec(ctx context.Context, tx pgx.Tx, b Bot, provider string, ttl time.Duration) (*hostclient.BotContainerSpec, error) {
	image, err := newestImage(ctx, tx)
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
	prefer := ""
	if s.Warm { // it has the lane's session
		prefer = s.ReuseHost
	}
	host, err := pickContainerHost(ctx, tx, s.Account, s.Bot.Host, prefer, s.Now)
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
	// Each turn has a container of its own: no warm agent carries over, only its session (container_sessions.go).
	if spec.Session, err = containerSession(ctx, tx, s, host); err != nil {
		return Dispatch{}, err
	}
	s.Args.ReuseAgentID, s.Args.Container = "", spec
	if s.Placed != nil {
		s.Placed(host)
	}
	return enqueueBefore(ctx, tx, host, hostclient.BotTurnStartKind, s.Args, containerStartTTL, s.Before, s.Now)
}

func (ContainerLauncher) CollectWorkspace(ctx context.Context, tx pgx.Tx, s CollectSpec) (Dispatch, error) {
	s.Args.Container = true
	return enqueue(ctx, tx, s.Host, hostclient.BotWorkspaceCollectKind, s.Args, collectTTL, s.Now)
}

// RunGate runs the gate in a container of its own, on the bot's host when it has one, else the one it
// prefers while that is a ready container host, else the first: with the bot's files, its account's
// read-only SQL and the pdw route, and no model provider.
func (ContainerLauncher) RunGate(ctx context.Context, tx pgx.Tx, s GateSpec) (Dispatch, error) {
	host, err := pickContainerHost(ctx, tx, s.Account, s.Bot.Host, s.PreferHost, s.Now)
	if err != nil {
		return Dispatch{}, err
	}
	image, err := newestImage(ctx, tx)
	if err != nil {
		return Dispatch{}, err
	}
	s.Args.LaneID, s.Args.AfterTurn, s.Args.KeepFiles = "", "", nil // a folder of a host's
	s.Args.Container = &hostclient.BotContainerSpec{Image: image, Routes: []string{"pdw"}, TTLSeconds: int64(runcreds.MaxGateTTL / time.Second)}
	return enqueueBefore(ctx, tx, host, hostclient.BotGateRunKind, s.Args, cmp.Or(s.TTL, gateTTL), s.Before, s.Now)
}

// TurnContainer returns the turn's runtime, bound container (empty until mint) and whether
// the turn is active. Another account's or host's turn is ErrNotFound.
func (s *Store) TurnContainer(ctx context.Context, account int64, host, id string) (runtime, container string, active bool, err error) {
	if !uuidRe.MatchString(id) {
		return "", "", false, ErrNotFound
	}
	err = s.DB.QueryRow(ctx, `SELECT runtime, container_id, status IN ('starting', 'running')
		FROM bot_turns WHERE id = $1 AND account_id = $2 AND host = $3`,
		id, account, host).Scan(&runtime, &container, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, ErrNotFound
	}
	return runtime, container, active, err
}

// TurnBot is the bot whose turn id host has run or runs, whatever became of the turn.
func (s *Store) TurnBot(ctx context.Context, account int64, host, id string) (string, error) {
	if !uuidRe.MatchString(id) {
		return "", ErrNotFound
	}
	var bot string
	err := s.DB.QueryRow(ctx, `SELECT bot_id::text FROM bot_turns WHERE id = $1 AND account_id = $2 AND host = $3`, id, account, host).Scan(&bot)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return bot, err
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

// steeredByFinishTx records what the agent of container turn id got while it worked, by its host's word as the turn ends:
// the results of the send_messages come apart, and one that came after the end would have its message queued again.
// What is not among commands was refused, or will be: its result has it queued (Engine.steered).
func steeredByFinishTx(ctx context.Context, tx pgx.Tx, id string, commands []string, now time.Time) error {
	commands = slices.DeleteFunc(slices.Clone(commands), func(c string) bool { return !uuidRe.MatchString(c) })
	if len(commands) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_messages SET steered_at = $3 WHERE turn_id = $1 AND steer_command_id = ANY($2::uuid[]) AND steered_at IS NULL`, id, commands, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET note_command_id = NULL, note_from_id = NULL, noted_at = $3 WHERE id = $1 AND note_command_id = ANY($2::uuid[])`, id, commands, now)
	return err
}

// FinishContainer ends the container turn host is running once its agent finished: finish.Error
// fails it; else its final text after the turn's last `bot reply` is posted as the bot's reply
// unless already posted or quiet (HEARTBEAT_OK / NO_REPLY; countedAnswerTx) or a reflection's, which is only its
// summary, and the turn succeeds — unless the answer is a provider/API error, which fails the turn
// and retries it once. The server matches the reply ids the host saw against the turn's recorded
// replies (hostclient.AnswerAfterReplies) and posts nothing extra if one of them was not seen, as when
// the host's client is too old to send them. If the turn already ended itself with `intelligence bot done`,
// FinishContainer still posts any trailing final answer while unsettled and is an idempotent no-op
// once settled.
func (s *Store) FinishContainer(ctx context.Context, account int64, host, turnID string, finish hostclient.BotContainerFinish) (Turn, error) {
	errText := strings.TrimSpace(finish.Error)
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
		if err := steeredByFinishTx(ctx, tx, t.ID, finish.Steered, now); err != nil {
			return err
		}
		if err := noteSessionTx(ctx, tx, t.ID, finish.Session, now); err != nil {
			return err
		}
		if errText != "" && errText != hostclient.BotAgentErrored {
			if alreadyDone {
				return nil // the turn already succeeded via `bot done`
			}
			nonProviderFail = true
			return nil
		}
		if msg, ok := DetectProviderError(t.Provider, clipReply(finish.Answer)); ok {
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
		answer, err := countedAnswerTx(ctx, tx, *t, finish)
		if err != nil {
			return err
		}
		answer = clipReply(answer)
		if !mayAnswer(*t) || answer == "" {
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
		if t.Replied || t.Held {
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
			VALUES ($1, $2, $3, 'bot', $4, $5, $6, $7, $8)`, account, t.BotID, t.ThreadID, a.Origin, a.Name, hidePairing(answer), t.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1`, t.ThreadID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET replied = true, outcome = 'replied' WHERE id = $1`, t.ID); err != nil {
			return err
		}
		s.lookAtPostedTx(ctx, tx, *t, now) // its agent is gone, so its text cannot be sent back
		return nil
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
