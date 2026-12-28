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

// eligibleTrainHosts lists hosts in preference order. The second result distinguishes
// a missing host from a current host whose connection cannot sign commands.
func (e *Engine) eligibleTrainHosts(ctx context.Context, q rowQuerier, k queueRepo, a trainAuthority) ([]string, bool, error) {
	var hosts []string
	online := false
	for _, host := range a.hosts() {
		on, _ := a.on(host)
		current, eligible, err := e.trainAvailability(ctx, q, k, on)
		if err != nil {
			return nil, false, err
		}
		online = online || current
		if eligible {
			hosts = append(hosts, host)
		}
	}
	return hosts, online, nil
}

func (e *Engine) onlineHost(ctx context.Context, q rowQuerier, k queueRepo, a trainAuthority) (trainAuthority, bool, error) {
	hosts, _, err := e.eligibleTrainHosts(ctx, q, k, a)
	if err != nil || len(hosts) == 0 {
		return trainAuthority{}, false, err
	}
	on, ok := a.on(hosts[0])
	return on, ok, nil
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
		hosts, _, err := e.eligibleTrainHosts(ctx, tx, k, a)
		if err != nil || len(hosts) == 0 {
			return err
		}
		// Give a disconnected host time to come back. A live stream on the
		// wrong version or without signing cannot take the next command.
		// A reservation is safe to retire under the same row lock as authorizeTrain.
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains t WHERE account_id=$1 AND repo=$2 AND state='releasing'
 AND release_phase IN ('assembling','testing','checking','triage','ready','reserved') AND NOT (host=ANY($4)) AND NOT EXISTS (
 SELECT 1 FROM host_status h WHERE h.name=t.host AND NOT ephemeral AND NOT intermittent AND NOT draining AND NOT archived
 AND NOT online AND last_seen>$3) FOR UPDATE OF t`, k.account, k.repo, e.Now().Add(-lostHostAfter), hosts)
		if err != nil {
			return err
		}
		lost, err := pgx.CollectRows(rows, readRelease)
		if err != nil || len(lost) == 0 {
			return err
		}
		for _, t := range lost {
			if err := t.abort(ctx, tx, "its host is gone or cannot take commands: "+hosts[0]+" assembles and tests again", true, e.Now()); err != nil {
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
		a.sampling.spawn(&a.sampling.passes, func() {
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
