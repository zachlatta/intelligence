package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A run that the queue moves by itself stays with its new host for good once it has started, and comes
// back to that host's queue after each answer. So the host must have had room for it most of the last
// hours, not only in this minute. When the run's own host did not either, it must have had room at least
// as often as that one: then waiting there is no better.
const (
	usualRoomWindow = 6 * time.Hour
	// usualRoomMinutes is the least history to judge by; with less, the room now decides alone.
	usualRoomMinutes = 60
	// usualRoomShare is the share of those minutes in which the run must have had room.
	usualRoomShare = 0.5
)

// roomShare is in how many of a host's measured minutes of usualRoomWindow a run would have had room there.
type roomShare struct{ room, minutes int }

// judged says whether there are minutes enough to go by.
func (s roomShare) judged() bool { return s.minutes >= usualRoomMinutes }

// usual says whether the host usually has room, as one without the minutes to judge it by is taken to.
func (s roomShare) usual() bool {
	return !s.judged() || float64(s.room) >= usualRoomShare*float64(s.minutes)
}

// atLeast says whether s is as large a share as o, or larger.
func (s roomShare) atLeast(o roomShare) bool { return s.room*o.minutes >= o.room*s.minutes }

func (s roomShare) percent() string {
	return fmt.Sprintf("%.0f%%", 100*float64(s.room)/float64(s.minutes))
}

// usualRoom says which hosts the queue may move a run to by itself. A nil one was not read, and bars none.
type usualRoom struct {
	// lacking are the hosts it may not go to, whatever room they have now, and why.
	lacking map[string]string
	// asFull are hosts that usually lack room too, but had it at least as often as the run's own host:
	// it may go there only to start now.
	asFull []string
}

// movable are those of hosts that the run may go to when they can start it now.
func (u *usualRoom) movable(hosts []string) []string {
	if u == nil {
		return hosts
	}
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return u.lacking[h] != "" })
}

// usual are those of hosts that usually have room for the run, or are its own: it may also wait there.
func (u *usualRoom) usual(hosts []string) []string {
	if u == nil {
		return hosts
	}
	return slices.DeleteFunc(u.movable(hosts), func(h string) bool { return slices.Contains(u.asFull, h) })
}

// usualHosts says which of hosts the queue may move run r to by itself, to work in ref: the ones that
// usually have room for it, and to start at once also those that had it in at least as large a share of
// the window as r's own host, which is judged the same way. r's own host is never barred, and none is for
// a run that starts whatever the load. The read is a long one: ask before taking any queue lock.
func (e *Engine) usualHosts(ctx context.Context, tx pgx.Tx, hosts []string, r run, ref repoRef, selected bool) (*usualRoom, error) {
	u := &usualRoom{lacking: map[string]string{}}
	if r.skipsQueue() {
		return u, nil
	}
	var own *roomShare // read for the first host that usually lacks room
	var compared bool
	for _, h := range hosts {
		if h == r.Host {
			continue
		}
		if box, err := IsDevbox(ctx, tx, h); err != nil {
			return nil, err
		} else if box {
			continue
		}
		there, err := e.shareWithRoom(ctx, tx, h, r, ref, selected)
		if err != nil {
			return nil, err
		}
		if there.usual() {
			continue
		}
		if own == nil {
			own = &roomShare{}
			if compared, err = staysUp(ctx, tx, r.Host); err != nil {
				return nil, err
			}
			if compared {
				if *own, err = e.shareWithRoom(ctx, tx, r.Host, r, ref, selected); err != nil {
					return nil, err
				}
			}
		}
		if own.judged() && there.atLeast(*own) {
			u.asFull = append(u.asFull, h)
			continue
		}
		why := fmt.Sprintf("had room for it in only %d of its last %d minutes (%s): under half", there.room, there.minutes, there.percent())
		switch {
		case own.judged():
			why += fmt.Sprintf(", and a smaller share than %s's %d of %d (%s)", r.Host, own.room, own.minutes, own.percent())
		case compared:
			why += fmt.Sprintf(", and %s has only %d measured minutes to compare with (it takes %d)", r.Host, own.minutes, usualRoomMinutes)
		}
		u.lacking[h] = why
		e.logAdmission(h, r.ID, "not moved here", why, "none")
	}
	return u, nil
}

// staysUp says whether host is a permanent host: no burst devbox, and no laptop. Only the usual room of
// such a host is compared with another's.
func staysUp(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var stays bool
	err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND NOT ephemeral AND NOT intermittent)", host).Scan(&stays)
	return stays, err
}

type (
	usualPassKey struct{}
	lookingKey   struct{}
)

// usualPass is what one pass of the queue remembers of usual room.
type usualPass struct {
	history map[string][]recentMinute // each host's minutes of the window, read once
	passed  map[string]string         // by run and host it waits on: the hosts with room now it was kept from, and why
}

// withUsualPass has the checks under ctx, all of one pass, share what they read of the hosts' last hours.
func withUsualPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, usualPassKey{}, &usualPass{map[string][]recentMinute{}, map[string]string{}})
}

func usualPassOf(ctx context.Context) *usualPass {
	p, _ := ctx.Value(usualPassKey{}).(*usualPass)
	return p
}

// usualHistory is host's minutes of usualRoomWindow, oldest first. Do not change them.
func (e *Engine) usualHistory(ctx context.Context, tx pgx.Tx, host string) ([]recentMinute, error) {
	pass := usualPassOf(ctx)
	if pass != nil {
		if history, ok := pass.history[host]; ok {
			return history, nil
		}
	}
	now := e.Now()
	history, err := loadRecentMinutes(ctx, tx, host, now.Add(-usualRoomWindow), now)
	if err == nil && pass != nil {
		pass.history[host] = history
	}
	return history, err
}

// passedOver says which of hosts have room now for a, which u keeps from them, and why ("" for none). It
// only looks, so it needs no queue lock and a saved setup being made there goes on.
func (e *Engine) passedOver(ctx context.Context, tx pgx.Tx, u *usualRoom, hosts []string, a asking) (string, error) {
	if u == nil || len(u.lacking) == 0 {
		return "", nil
	}
	hosts = slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return u.lacking[h] == "" })
	in, err := e.admitting(context.WithValue(ctx, lookingKey{}, true), tx, hosts, a, false)
	if err != nil {
		return "", err
	}
	why := make([]string, len(in))
	for i, h := range in {
		why[i] = h.host + " has room now, but " + u.lacking[h.host]
	}
	return strings.Join(why, "; "), nil
}

// notePassedOver has the pass say in r's queue_reason (whyHere) which hosts with room now it was kept from.
func (e *Engine) notePassedOver(ctx context.Context, tx pgx.Tx, r run, u *usualRoom, hosts []string, a asking) error {
	pass := usualPassOf(ctx)
	if pass == nil {
		return nil
	}
	why, err := e.passedOver(ctx, tx, u, hosts, a)
	if why != "" {
		pass.passed[r.ID+" "+r.Host] = why
	}
	return err
}

// passedOverNote is what notePassedOver noted of r where it waits, or "".
func passedOverNote(ctx context.Context, r run) string {
	if pass := usualPassOf(ctx); pass != nil {
		return pass.passed[r.ID+" "+r.Host]
	}
	return ""
}

type usualRoomKey struct{}

// withUsualRoom reads which hosts usually lack room for the run that where selects, if mayMove says the
// queue may move it now, for usualFrom to answer by under the queue locks. Call it with none held.
func (e *Engine) withUsualRoom(ctx context.Context, where, arg string, mayMove func(pgx.Tx, run) (bool, error)) (context.Context, error) {
	var read *usualRoom
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+where, arg))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if may, err := mayMove(tx, r); err != nil || !may {
			return err
		}
		repos, err := runPlacementRepos(ctx, tx, r)
		if err != nil {
			return err
		}
		hosts, err := e.eligibleHosts(ctx, tx, r.work(repos))
		if err != nil {
			return err
		}
		ref, selected := repoRef{r.Host, r.Repo}, r.ProjectSelected
		if r.Status == WaitingDependency || r.Status == DependencyBlocked { // as placeReleased places it
			if ref, selected = (repoRef{}), len(repos) > 0; selected {
				ref = repos[0]
			}
		}
		read, err = e.usualHosts(ctx, tx, hosts, r, ref, selected)
		return err
	})
	if err != nil || read == nil {
		return ctx, err
	}
	return context.WithValue(ctx, usualRoomKey{}, read), nil
}

// usualFrom is what withUsualRoom read, or nil when it read nothing.
func usualFrom(ctx context.Context) *usualRoom {
	u, _ := ctx.Value(usualRoomKey{}).(*usualRoom)
	return u
}

// shareWithRoom is in how many of the measured minutes of usualRoomWindow r would have had room on host,
// by the check that decides there and host's own limits. What Intelligence's runs used in them counts as
// used.
func (e *Engine) shareWithRoom(ctx context.Context, tx pgx.Tx, host string, r run, ref repoRef, selected bool) (roomShare, error) {
	var s roomShare
	repo := ref.dir
	if repo != "" { // host's own folder for it (admitting)
		places, err := loadRepoPlaces(ctx, tx, r.Account)
		if err != nil {
			return s, err
		}
		repo, _ = places.on(host, ref)
	}
	est, err := repositoryMemory(ctx, tx, r.Account, host, r.WorkflowID, repo, selected)
	if err != nil {
		return s, err
	}
	c, err := e.pastCapacity(ctx, tx, host, r.WorkflowID)
	if err != nil {
		return s, err
	}
	k := candidate{ID: r.ID, Memory: est.Bytes, Workflow: r.WorkflowID, Scheduled: r.Scheduled}
	history, err := e.usualHistory(ctx, tx, host)
	if err != nil {
		return s, err
	}
	from := 0
	ceiling := c.m.MemCeiling
	for i, m := range history {
		for m.At.Sub(history[from].At) >= pressureHistory {
			from++
		}
		if !m.Complete {
			continue
		}
		s.minutes++
		c.m = minute{At: m.At, CPUs: m.CPUs, CPU: m.CPU, Load1: m.Load1, MemTotal: m.MemTotal, MemCeiling: ceiling, MemMin: m.MemAvailable, Complete: true}
		c.judge(history[from : i+1])
		if c.fits(k, false) == "" && !c.stoppedFor(k) {
			s.room++
		}
	}
	return s, nil
}

// pastCapacity is host as its past minutes are judged, for a run of workflowID: its limits, its measured
// CPU and the most memory it can have, without a minute or runs. What only the present decides (whether
// host sends measurements, is away or is low on disk) is not in it: that is asked when the run asks for
// room (loadCapacity). It only reads, so a host that is merely considered keeps the saved setup it makes.
func (e *Engine) pastCapacity(ctx context.Context, tx pgx.Tx, host, workflowID string) (*capacity, error) {
	ov, err := loadHostOverride(ctx, tx, host)
	if err != nil {
		return nil, err
	}
	l, flags := applyHostOverride(e.Limits, ov)
	c := &capacity{host: host, limits: l, overrides: flags}
	newest, err := loadMinute(ctx, tx, host, l, e.Now(), time.Time{}, false)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	c.m.MemCeiling = newest.MemCeiling
	c.cores, err = e.workflowCores(ctx, tx, host, workflowID)
	return c, err
}

// stoppedFor says whether the host's own signals stopped starts like k's in a past minute. The checks
// that decide now let a run start on a host where no run is going, whatever the signals say, as waiting
// would free nothing. Which runs were going in a past minute is not known, so there the signals count.
func (c *capacity) stoppedFor(k candidate) bool {
	return c.decidedBy() == decidedDynamic && c.signalled(k, false) != "" || c.limits.HeavyStartChecks && c.short && c.heavy(k)
}
