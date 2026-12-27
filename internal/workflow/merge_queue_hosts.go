package workflow

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	// lostHostAfter is how long a release's host may be silent before another one starts over. A
	// restart of the host's client, or a short loss of its network, is well under it.
	lostHostAfter = 5 * time.Minute
	cleanEvery    = 10 * time.Minute
)

type trainReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// on is the authority bound to host: only that host's identity signs for what runs there.
func (a trainAuthority) on(host string) (trainAuthority, bool) {
	if a.host.Name == host {
		return a, true
	}
	i := slices.IndexFunc(a.others, func(b trainBinding) bool { return b.host.Name == host })
	if i < 0 {
		return trainAuthority{}, false
	}
	b := a.others[i]
	// Keep every host, so on finds the way back.
	a.others = append(slices.Delete(slices.Clone(a.others), i, i+1), trainBinding{a.host, a.signer})
	a.host, a.signer = b.host, b.signer
	return a, true
}

func (a trainAuthority) hosts() []string {
	out := []string{a.host.Name}
	for _, b := range a.others {
		out = append(out, b.host.Name)
	}
	return out
}

// onlineHost is a bound to its first host that can work now, or a itself when none can.
func (e *Engine) onlineHost(ctx context.Context, q trainReader, k queueRepo, a trainAuthority) (trainAuthority, error) {
	if len(a.others) == 0 {
		return a, nil
	}
	for _, host := range a.hosts() {
		on, _ := a.on(host)
		if ok, err := e.trainOnline(ctx, q, k, on); err != nil || ok {
			return on, err
		}
	}
	return a, nil
}

// leaveLostHost ends the release being prepared on a host that is gone, when another one can work: its
// changes keep their place, and are assembled and tested again in full over there. What the lost host
// may still be running, or report when it is back, belongs to a release that is over. A release whose
// push may have gone out never moves: only what its own host and the branch show settles it.
func (e *Engine) leaveLostHost(ctx context.Context, k queueRepo, a trainAuthority) error {
	if len(a.others) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := readQueueSettings(ctx, tx, k); errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains t WHERE account_id=$1 AND repo=$2 AND state='releasing'
 AND release_phase IN ('assembling','testing','checking','triage','ready') AND NOT EXISTS (
 SELECT 1 FROM host_status h WHERE h.name=t.host AND NOT ephemeral AND NOT intermittent AND NOT draining AND NOT archived
 AND (online OR last_seen>$3)) FOR UPDATE OF t`, k.account, k.repo, e.Now().Add(-lostHostAfter))
		if err != nil {
			return err
		}
		lost, err := pgx.CollectRows(rows, readRelease)
		if err != nil || len(lost) == 0 {
			return err
		}
		to, err := e.onlineHost(ctx, tx, k, a)
		if err != nil {
			return err
		}
		if ok, err := e.trainOnline(ctx, tx, k, to); err != nil || !ok {
			return err // nobody can take it over: it waits for its own host
		}
		for _, t := range lost {
			if err := t.abort(ctx, tx, "its host is gone: "+to.host.Name+" assembles and tests again", true, e.Now()); err != nil {
				return err
			}
		}
		return nil
	})
}

// cleanHosts asks each host now and then to remove the checkouts of releases that are over.
func (e *Engine) cleanHosts(k queueRepo, a trainAuthority) {
	if a.signer == nil {
		return
	}
	now := e.Now()
	for _, host := range a.hosts() {
		if at, ok := a.sampling.cleaned.Load(host); ok && now.Sub(at.(time.Time)) < cleanEvery {
			continue
		}
		a.sampling.cleaned.Store(host, now)
		on, _ := a.on(host)
		a.sampling.passes.Go(func() {
			ctx, cancel := context.WithTimeout(a.lifetime, 20*time.Second)
			defer cancel()
			if err := e.cleanHost(ctx, k, on); err != nil && ctx.Err() == nil {
				log.Printf("release checkouts on %s: %v", host, err)
			}
		})
	}
}

func (e *Engine) cleanHost(ctx context.Context, k queueRepo, a trainAuthority) error {
	online, err := e.trainOnline(ctx, e.p, k, a)
	if err != nil || !online {
		return err // it is asked again when it is back
	}
	// Every release that is not over keeps its checkout, whichever repository's it is.
	rows, err := e.p.Query(ctx, `SELECT DISTINCT release_build->>'Checkout' FROM repo_merge_trains
 WHERE state='releasing' AND host=$1 AND coalesce(release_build->>'Checkout','')<>'' ORDER BY 1`, a.host.Name)
	if err != nil {
		return err
	}
	keep, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(keep) == 0 {
		keep = nil
	}
	if s := e.inspectTrain(ctx, k, a, trainQuestion{a.host.Name, hostclient.TrainInspection{Kind: "clean", Keep: keep}}); s.Result == "fail" {
		return errors.New("some could not be deleted")
	}
	return nil
}
