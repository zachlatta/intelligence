package web

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

type boxHub struct {
	streams sync.Map // stream id -> authenticated control socket
	tickets sync.Map // unpredictable single-use ticket -> *displayEnd
}

type displayEnd struct {
	actor   box.Actor
	target  box.Actor
	key     box.Key
	request boxwire.Request
	expires time.Time
	pair    chan *websocket.Conn
	done    chan struct{}
}

func (a *app) reserveDisplay(w http.ResponseWriter, r *http.Request, actor box.Actor, k box.Key, in boxwire.Action, exec bool) error {
	ctx := r.Context()
	if exec != (len(in.Args) > 0) || exec && in.Terminal != "" || in.Terminal != "" && !uuidPattern.MatchString(in.Terminal) {
		return box.ErrConflict
	}
	p, err := json.Marshal(in.Args)
	if err != nil || len(p) > boxwire.Max-128 {
		return box.ErrConflict
	}
	b, err := a.boxes().Status(ctx, actor, k.ID)
	if err != nil {
		return err
	}
	target := box.Actor{Account: actor.Account, Host: b.Host}
	if _, ok := a.displays.streams.Load(a.boxStream(ctx, target)); !ok {
		return box.ErrConflict
	}
	var id string
	if exec {
		id, err = a.boxes().Exec(ctx, actor, k)
	} else {
		id, err = a.boxes().Attach(ctx, actor, k, in.Terminal)
	}
	if err != nil {
		return err
	}
	d := &displayEnd{actor: actor, target: target, key: k, request: boxwire.Request{ID: id, Args: in.Args, Resume: in.Terminal != ""}, expires: time.Now().Add(20 * time.Second)}
	token := newStreamID()
	a.displays.tickets.Store(token, d)
	time.AfterFunc(20*time.Second, func() {
		if a.displays.tickets.CompareAndDelete(token, d) {
			a.detachDisplay(d, nil)
		}
	})
	writeJSONStatus(w, 201, boxwire.Ticket{Token: token, Terminal: id})
	return nil
}
func (a *app) detachDisplay(d *displayEnd, exit *int) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.boxes().Detach(ctx, d.actor, d.key, d.request.ID, exit)
}

func (a *app) display(w http.ResponseWriter, r *http.Request) {
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	actor := box.Actor{Account: acct.ID, Host: host}
	if !a.permitBox(w, r, actor) {
		return
	}
	token := r.Header.Get(boxwire.TicketHeader)
	raw, _ := a.displays.tickets.Load(token)
	d, _ := raw.(*displayEnd)
	if d == nil || d.actor != actor || !time.Now().Before(d.expires) || !a.displays.tickets.CompareAndDelete(token, d) {
		http.Error(w, "display unavailable", http.StatusForbidden)
		return
	}
	var exit *int
	if d.pair == nil {
		defer func() { a.detachDisplay(d, exit) }()
	}
	ctx := r.Context()
	stream := a.boxStream(ctx, d.target)
	control, ok := a.displays.streams.Load(stream)
	session, live := a.displaySession(ctx, d)
	if !ok || !live {
		http.Error(w, "display ended", http.StatusConflict)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(boxwire.Max + 2)
	if d.pair != nil {
		select {
		case d.pair <- conn:
			<-d.done
		case <-d.done:
		case <-ctx.Done():
		}
		return
	}
	peer := &displayEnd{actor: d.target, target: d.target, key: d.key, request: d.request, expires: time.Now().Add(15 * time.Second), pair: make(chan *websocket.Conn), done: make(chan struct{})}
	defer close(peer.done)
	grant := newStreamID()
	a.displays.tickets.Store(grant, peer)
	defer a.displays.tickets.Delete(grant)
	msg := &boxwire.Control{Assignment: boxwire.Assignment{ID: d.key.ID, Session: session, Generation: d.key.Generation}, Token: grant, Terminal: d.request}
	send, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = hostclient.WriteFrame(send, control.(*websocket.Conn), hostclient.Frame{Type: hostclient.BoxFrame, Box: msg})
	cancel()
	if err != nil {
		return
	}
	select {
	case remote := <-peer.pair:
		exit = a.copyDisplay(ctx, d, conn, remote)
	case <-time.After(time.Until(peer.expires)):
	case <-ctx.Done():
	}
}

func (a *app) displaySession(ctx context.Context, d *displayEnd) (string, bool) {
	var id string
	err := a.cfg.DB.QueryRow(ctx, `SELECT e.id::text FROM shell_sessions e JOIN boxes b ON b.id=e.box_id
 JOIN box_terminals t ON t.box_id=b.id AND t.generation=e.generation
 WHERE e.account_id=$1 AND b.id=$2 AND b.generation=$3 AND e.generation=$3 AND e.host=$4
 AND b.phase='running' AND e.ended_at IS NULL AND t.id=$5 AND t.state='attached'`, d.actor.Account, d.key.ID, d.key.Generation, d.target.Host, d.request.ID).Scan(&id)
	return id, err == nil
}

func (a *app) copyDisplay(ctx context.Context, d *displayEnd, client, remote *websocket.Conn) *int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make(chan *int, 2)
	var progress atomic.Bool
	pump := func(from, to *websocket.Conn, host bool) {
		var exit *int
		defer func() { ended <- exit }()
		for {
			p, err := boxwire.Receive(ctx, from, host)
			if err != nil {
				return
			}
			if p[1] == boxwire.Exit {
				code := boxwire.Code(p)
				exit = &code
			}
			if boxwire.Send(ctx, to, p) != nil || exit != nil || p[1] == boxwire.Detach {
				return
			}
			progress.Store(true)
		}
	}
	go pump(client, remote, false)
	go pump(remote, client, true)
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case exit := <-ended:
			return exit
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if _, ok := a.displaySession(ctx, d); !ok || a.boxStream(ctx, d.actor) == "" || a.boxStream(ctx, d.target) == "" {
				return nil
			}
			if _, err := a.cfg.DB.Exec(ctx, "UPDATE box_terminals SET last_activity_at=$2 WHERE id=$1 AND state='attached'", d.request.ID, a.cfg.Now()); err != nil {
				return nil
			}
			// A forwarded frame proves progress on both sockets. A pong can
			// sit behind output when the client is draining slowly. Probe
			// only quiet relays and allow traffic to resume during a probe.
			// A blocked send still has its own deadline in boxwire.Send.
			if progress.Swap(false) {
				continue
			}
			ping, stop := context.WithTimeout(ctx, 5*time.Second)
			err := client.Ping(ping)
			if err == nil {
				err = remote.Ping(ping)
			}
			stop()
			if err != nil && !progress.Load() {
				return nil
			}
		}
	}
}
