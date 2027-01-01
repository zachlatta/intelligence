package web

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// streamPing is how often the server pings each host's stream: it notices a host that went away,
// and records that the host is still there (it is online while seen within a minute).
const streamPing = 20 * time.Second

// streamPingTimeout is how long the server waits for a ping's pong before it drops the stream.
const streamPingTimeout = 15 * time.Second

// stream serves a host's stream: hello, then the host's frames, each acked, while commands go down.
// The stream takes the host over from any stream it had, on this server instance or another, and
// ends when a newer one does.
// A host streams with its own key (accounts.Store.Collect), which is good for its name only.
func stream(a *app) http.HandlerFunc {
	cfg, reg, changes := a.cfg, a.reg, a.changes
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		if !hostclient.ValidName(host) {
			http.Error(w, "bad host name", http.StatusBadRequest)
			return
		}
		key, _ := bearerOf(r)
		ok, err := a.store.HostKey(r.Context(), host, key)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !ok {
			http.Error(w, "bad or missing host key: join an account (POST /api/host-enrollments)", http.StatusUnauthorized)
			return
		}
		cursors, err := reg.TranscriptCursors(r.Context(), host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		hosts, err := reg.AccountHostNames(r.Context(), host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		accountID, err := reg.AccountIDForHost(r.Context(), host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// subscribe before reading the keys, so a devbox that changes before the hello is not missed
		var devboxChanged <-chan struct{}
		if accountID > 0 {
			var stopDevbox func()
			devboxChanged, stopDevbox = changes.Subscribe(fleet.DevboxTopic(accountID))
			defer stopDevbox()
		}
		devboxKeys, err := reg.AccountDevboxHostKeys(r.Context(), host, cfg.DevboxTailnetDomain)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		private, err := reg.AccountPrivate(r.Context(), host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{hostclient.BotFilesProtocol}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(hostclient.MaxFrame)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		// subscribe before attaching, so a newer stream attaching meanwhile is not missed
		replaced, stop := changes.Subscribe(fleet.StreamTopic(host))
		defer stop()
		id := newStreamID()
		if err := reg.Attach(ctx, host, id, cfg.Now()); err != nil {
			log.Printf("stream %s: %v", host, err)
			return
		}
		if a.sched != nil && cfg.WorkflowContainerRuntime {
			a.background(func(rctx context.Context) {
				if err := a.sched.ReconcileCleanupsForHost(rctx, host); err != nil {
					log.Printf("stream %s: reconcile cleanups: %v", host, err)
				}
			})
		}
		defer func() {
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := reg.Detach(dctx, host, id); err != nil {
				log.Printf("stream %s: %v", host, err)
			}
			a.refreshReleaseHost(dctx, host)
		}()
		if err := hostclient.WriteFrame(ctx, conn, hostclient.Frame{Type: hostclient.HelloFrame, Hello: &hostclient.Hello{Cursors: cursors, Hosts: hosts, DevboxHostKeys: devboxKeys, Private: private}}); err != nil {
			return
		}
		a.displays.streams.Store(id, conn)
		defer a.displays.streams.Delete(id)
		retryReport := make(chan struct{})
		var sign trainSign
		signs := a.signsReleases(r)
		if a.wf != nil && signs {
			sign = a.wf.SignTrain
		}
		defer a.releaseStreams.attach(id, signs)()
		a.refreshReleaseHost(ctx, host)
		var starts streamStarts
		go func() {
			defer cancel()
			if err := sendCommands(ctx, cfg, reg, changes, conn, host, id, devboxKeys, private, devboxChanged, replaced, retryReport, sign, &starts); err != nil && ctx.Err() == nil {
				log.Printf("stream %s: %v", host, err)
			}
		}()
		// The loop below only reads: the frames are stored and acked on their own goroutines. A
		// pong (to the server's ping, and the server's to the host's) is read only while a read is
		// running, so a frame that took longer to store than a ping waits would otherwise drop the
		// stream before its ack, and the host would send the same frames again on every stream.
		// Transcript batches have their own goroutine, in order, so a large one does not hold up
		// the host's reports. A turn's start waits on its running ack before doing any work.
		// Store those updates in order too, without waiting on an unrelated report.
		var workers sync.WaitGroup
		defer workers.Wait() // after cancel (deferred later, so run first): the frames being stored stop
		transcripts := make(chan hostclient.Frame, 16)
		defer close(transcripts)
		updates := make(chan hostclient.Frame, streamBacklog)
		defer close(updates)
		frames := make(chan hostclient.Frame, streamBacklog)
		defer close(frames)
		defer cancel()
		workers.Go(func() {
			for f := range updates {
				if err := hostclient.WriteFrame(ctx, conn, storeFrame(ctx, a, host, id, f, true)); err != nil {
					cancel()
				}
			}
		})
		workers.Go(func() {
			for f := range transcripts {
				if err := hostclient.WriteFrame(ctx, conn, receive(ctx, a, host, id, f)); err != nil {
					cancel()
				}
			}
		})
		workers.Go(func() {
			reportedRetrySupport := false
			var version string
			var reported bool
			for f := range frames {
				ack := receive(ctx, a, host, id, f)
				if ack.Error == "" && f.Type == hostclient.ReportFrame && f.Report != nil && (!reported || version != f.Report.Version) {
					reported, version = true, f.Report.Version
					a.refreshReleaseHost(ctx, host)
				}
				if err := hostclient.WriteFrame(ctx, conn, ack); err != nil {
					cancel()
					continue
				}
				if !reportedRetrySupport && ack.Error == "" && f.Type == hostclient.ReportFrame && f.Report != nil && f.Report.StartRetryKeys {
					close(retryReport)
					reportedRetrySupport = true
				}
			}
		})
		// its pong is read by the loop below
		defer a.waits.join(host, accountID, func() error {
			pctx, cancel := context.WithTimeout(ctx, cfg.StreamPingTimeout)
			defer cancel()
			return conn.Ping(pctx)
		})()
		for {
			f, err := hostclient.ReadFrame(ctx, conn)
			if err != nil {
				return // the host went away, or dialed again
			}
			queue := frames
			if f.Type == hostclient.TranscriptFrame {
				queue = transcripts
			} else if f.Type == hostclient.CommandUpdateFrame && f.Update != nil && starts.has(f.Update.ID) {
				queue = updates
			}
			select {
			case queue <- f:
			case <-ctx.Done():
				return
			}
		}
	}
}

// streamBacklog is how many of a host's frames may wait to be stored while the stream goes on
// reading. A host waits for each frame's ack before its sender sends the next, so it has only a few
// in flight at a time (one per sender: its report loop, each running command's updates, and so on),
// and the reading should not have to wait for room.
const streamBacklog = 64

// Remember only starts sent on this stream. A late or replayed update
// outside the window takes the ordinary path with the same host check.
type streamStarts struct {
	mu   sync.Mutex
	ids  [streamBacklog]string
	next int
}

func (s *streamStarts) note(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids[s.next] = id
	s.next = (s.next + 1) % len(s.ids)
}

func (s *streamStarts) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return id != "" && slices.Contains(s.ids[:], id)
}

// newStreamID is a random (version 4) uuid naming one stream.
func newStreamID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// receive stores one of the host's frames and says how it went.
func receive(ctx context.Context, a *app, host, streamID string, f hostclient.Frame) hostclient.Frame {
	return storeFrame(ctx, a, host, streamID, f, false)
}

func storeFrame(ctx context.Context, a *app, host, streamID string, f hostclient.Frame, botStart bool) hostclient.Frame {
	cfg, reg := a.cfg, a.reg
	ack := hostclient.Frame{Type: hostclient.AckFrame, ID: f.ID}
	var err error
	switch {
	case f.Type == hostclient.ReportFrame && f.Report != nil:
		if f.Report.Name != host {
			err = fmt.Errorf("report for %q on %q's stream", f.Report.Name, host)
			break
		}
		err = reg.RecordStream(ctx, *f.Report, cfg.Now(), streamID)
	case f.Type == hostclient.TranscriptFrame && f.Transcript != nil:
		b := f.Transcript
		if b.Host != host || b.AgentID == "" || b.Epoch == "" {
			err = errors.New("bad transcript batch: host (this stream's), agentId and epoch are required")
			break
		}
		err = reg.StoreTranscript(ctx, *b, cfg.Now())
		switch {
		case errors.Is(err, fleet.ErrEpochChanged):
			ack.Code, err = hostclient.AckResend, nil
		case errors.Is(err, fleet.ErrUnknownAgent):
			ack.Code, err = hostclient.AckNotYet, nil
		}
	case f.Type == hostclient.CommandUpdateFrame && f.Update != nil:
		err = reg.UpdateCommand(ctx, host, *f.Update, cfg.Now())
		if errors.Is(err, fleet.ErrUnknownCommand) {
			err = nil // nothing to record, and nothing the host can do about it
		} else if err == nil {
			// A running bot start frees no capacity and advances neither
			// engine. Avoid reading its entire prompt again before the ack.
			if botStart && f.Update.Status == hostclient.CommandRunning {
				break
			}
			err = a.wf.CommandUpdated(ctx, f.Update.ID)                            // a workflow run waiting on it moves on
			if berr := a.botEngine.CommandUpdated(ctx, f.Update.ID); berr != nil { // a bot's turn or gate moves on
				log.Printf("bot command %s: %v", f.Update.ID, berr)
			}
			if err == nil {
				a.kickQueue(ctx) // a run that failed to start may make room
			}
		}
	case f.Type == hostclient.HostFrame && f.Host != nil:
		// A minute can release a queued wake before the next ping.
		// An empty frame must not reopen a host with stale resources.
		now := cfg.Now()
		err = reg.RecordHost(ctx, host, *f.Host, now)
		if err == nil && len(f.Host.Minutes) > 0 {
			_, err = reg.Seen(ctx, host, streamID, now)
		}
		if err == nil {
			a.kickQueue(ctx) // a fresh minute may show room for a queued run
		}
	case f.Type == hostclient.CapacityFrame && f.Capacity != nil:
		err = reg.RecordCapacity(ctx, host, *f.Capacity, cfg.Now())
		if err == nil {
			a.kickQueue(ctx) // fresh free disk may show room for a queued run
		}
	case f.Type == hostclient.UsageFrame && f.Usage != nil:
		err = reg.RecordUsage(ctx, host, *f.Usage, cfg.Now())
	case f.Type == hostclient.SchedulesFrame && f.Schedules != nil:
		err = reg.RecordSchedules(ctx, host, *f.Schedules, cfg.Now())
	case f.Type == hostclient.PermissionRestoreFrame && f.PermissionRestore != nil:
		var rows []hostclient.PermissionResolution
		rows, err = reg.PermissionRecords(ctx, host, f.PermissionRestore.AfterAgentID, f.PermissionRestore.AfterPermissionID)
		if err == nil {
			ack.PermissionRestore = &hostclient.PermissionRestore{Records: rows, More: len(rows) == hostclient.PermissionRestorePage}
		}
	case f.Type == hostclient.PermissionFrame && f.Permission != nil:
		err = reg.RecordPermission(ctx, host, *f.Permission, cfg.Now())
	case f.Type == hostclient.DiffFrame && f.Diff != nil:
		if f.Diff.WorkspaceID == "" {
			err = errors.New("bad diff: workspaceId is required")
			break
		}
		err = reg.RecordDiff(ctx, host, *f.Diff, cfg.Now())
	default:
		err = fmt.Errorf("unexpected %q frame", f.Type)
	}
	if err != nil {
		ack.Error = err.Error()
	}
	return ack
}

type trainSign func(context.Context, fleet.Command, *hostclient.Command) error

// sendCommands sends the host's commands down its stream: on connect every command without a
// result (it may not have arrived), then each new one as it is queued, on any server instance.
// It pings, so a stream whose host went away ends, and it ends the stream once a newer one has
// taken the host (replaced).
func sendCommands(ctx context.Context, cfg Config, reg *fleet.Registry, changes *fleet.Changes, conn *websocket.Conn,
	host, id string, initialKeys []hostclient.KnownHost, initialPrivate *hostclient.FleetPrivate,
	devboxChanged, replaced, retryReport <-chan struct{}, sign trainSign, starts *streamStarts) error {
	queued, stop := changes.Subscribe(fleet.CommandsTopic(host))
	defer stop()
	lastKeysJSON, _ := json.Marshal(initialKeys)
	lastPrivateJSON, _ := json.Marshal(initialPrivate)
	ping := time.NewTicker(cfg.StreamPing)
	defer ping.Stop()
	var files hostclient.BotFileStream
	options := fleet.ClaimOptions{StreamID: id, Replay: true}
	signKey := deriveEmbedSignKey(cfg)
	for {
		cmds, err := reg.Claim(ctx, host, options, cfg.Now())
		if err != nil {
			return err
		}
		options.Replay = false
		options.ReplayRetries = false
		for _, c := range cmds {
			w := c.Wire()
			w.ServerTime = cfg.Now()
			if c.Kind == hostclient.MergeQueueReleaseKind && (sign == nil || sign(ctx, c, &w) != nil) {
				if err := reg.FailUnsignedTrain(ctx, c, w.ServerTime); err != nil {
					log.Print("could not record unsigned release command")
				}
				continue
			}
			w.BotTurnKey = botTurnKeyOf(signKey, c)
			frame := hostclient.Frame{Type: hostclient.CommandFrame, Command: &w}
			if conn.Subprotocol() == hostclient.BotFilesProtocol && w.Kind == hostclient.BotTurnStartKind {
				frame, err = files.Pack(w)
				if err != nil {
					return err
				}
			}
			if w.Kind == hostclient.BotTurnStartKind {
				starts.note(w.ID)
			}
			if err := hostclient.WriteFrame(ctx, conn, frame); err != nil {
				return err // still sent: the next stream sends it again
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-queued:
			continue
		case <-devboxChanged:
			keys, err := reg.AccountDevboxHostKeys(ctx, host, cfg.DevboxTailnetDomain)
			if err != nil {
				return err
			}
			raw, _ := json.Marshal(keys)
			if string(raw) != string(lastKeysJSON) {
				lastKeysJSON = raw
				if err := hostclient.WriteFrame(ctx, conn, hostclient.Frame{Type: hostclient.DevboxHostKeysFrame, DevboxHostKeys: keys}); err != nil {
					return err
				}
			}
			continue
		case <-retryReport:
			retryReport = nil
			options.RetryReady = true
			options.ReplayRetries = true
			continue
		case <-replaced:
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, cfg.StreamPingTimeout)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				return fmt.Errorf("ping: %w", err)
			}
			// the account's private repositories, recent ids and secret names, again when they
			// changed (a run made since the hello), for the host's commit hooks
			private, err := reg.AccountPrivate(ctx, host)
			if err != nil {
				return err
			}
			if raw, _ := json.Marshal(private); string(raw) != string(lastPrivateJSON) {
				lastPrivateJSON = raw
				if err := hostclient.WriteFrame(ctx, conn, hostclient.Frame{Type: hostclient.PrivateStringsFrame, Private: private}); err != nil {
					return err
				}
			}
		}
		// seen: and still the host's stream?
		current, err := reg.Seen(ctx, host, id, cfg.Now())
		if err != nil {
			return err
		}
		if !current {
			conn.Close(websocket.StatusPolicyViolation, "a newer stream took over")
			return nil
		}
	}
}

// maxCommand bounds a command request (a prompt can be long).
const maxCommand = 1 << 20

const maxCommandTTL = 24 * time.Hour

// enqueueCommand queues a command for one of v's hosts: {"kind", "args", "ttl"}.
func enqueueCommand(a *app, v viewer) http.HandlerFunc {
	cfg, reg := a.cfg, a.reg
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.owned(v, w, r, r.PathValue("host")) {
			return
		}
		var req struct {
			Kind string          `json:"kind"`
			Args json.RawMessage `json:"args"`
			TTL  string          `json:"ttl"` // how long it may wait for the host; default 10m
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCommand))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad command: "+err.Error(), http.StatusBadRequest)
			return
		}
		ttl := 10 * time.Minute
		if req.TTL != "" {
			d, err := time.ParseDuration(req.TTL)
			if err != nil || d < time.Second || d > maxCommandTTL {
				http.Error(w, fmt.Sprintf("bad ttl %q: want a duration from 1s to %s", req.TTL, maxCommandTTL), http.StatusBadRequest)
				return
			}
			ttl = d
		}
		host := r.PathValue("host")
		c, err := reg.EnqueueWithAdmission(r.Context(), host, req.Kind, req.Args, ttl, cfg.Now(), a.wf.AdmitChat)
		var bad *fleet.BadCommandError
		switch {
		case errors.As(err, &bad):
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		case errors.Is(err, fleet.ErrArchivedAgent):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case errors.Is(err, fleet.ErrUnknownHost):
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		case err != nil:
			workflowError(w, err)
			return
		}
		w.Header().Set("Location", "/api/hosts/"+host+"/commands/"+c.ID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(c)
	}
}

// maxCommandWait bounds ?wait= on a command read.
const maxCommandWait = time.Minute

// showCommand returns a command to one of v's hosts; with ?wait=30s it waits up to that long for
// it to finish.
func showCommand(a *app, v viewer) http.HandlerFunc {
	reg, changes := a.reg, a.changes
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.owned(v, w, r, r.PathValue("host")) {
			return
		}
		var wait time.Duration
		if v := r.URL.Query().Get("wait"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < 0 || d > maxCommandWait {
				http.Error(w, fmt.Sprintf("bad wait %q: want a duration up to %s", v, maxCommandWait), http.StatusBadRequest)
				return
			}
			wait = d
		}
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		defer cancel()
		id := r.PathValue("id")
		changed, stop := changes.Subscribe(fleet.CommandTopic(id)) // before reading: no change is missed
		defer stop()
		for {
			c, err := reg.Command(r.Context(), id)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && c.Host != r.PathValue("host")) {
				http.Error(w, "no such command", http.StatusNotFound)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if c.Finished() || ctx.Err() != nil {
				writeJSON(w, c)
				return
			}
			select {
			case <-ctx.Done():
			case <-changed:
			}
		}
	}
}

func bearerOf(r *http.Request) (string, bool) {
	return strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
}
