package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// A run that the queue moves by itself stays with its new host for good once it has started, and comes
// back to that host's queue after each answer. So the host must have had room for it most of the last
// hours, not only in this minute.
const (
	usualRoomWindow = 6 * time.Hour
	// usualRoomMinutes is the least history to judge by; with less, the room now decides alone.
	usualRoomMinutes = 60
	// usualRoomShare is the share of those minutes in which the run must have had room.
	usualRoomShare = 0.5
)

// usualHosts are those of hosts that the queue may move run r to by itself, to work in ref: the ones
// that usually have room for it. r's own host stays among them, and so do all for a run that starts
// whatever the load. The read is a long one: ask before taking any queue lock.
func (e *Engine) usualHosts(ctx context.Context, tx pgx.Tx, hosts []string, r run, ref repoRef, selected bool) ([]string, error) {
	if r.skipsQueue() {
		return hosts, nil
	}
	var out []string
	for _, h := range hosts {
		if h != r.Host {
			why, err := e.usuallyLacksRoom(ctx, tx, h, r, ref, selected)
			if err != nil {
				return nil, err
			}
			if why != "" {
				e.logAdmission(h, r.ID, "not moved here", why, "none")
				continue
			}
		}
		out = append(out, h)
	}
	return out, nil
}

type usualRoomKey struct{}

// withUsualRoom reads which hosts usually lack room for the run that where selects, if mayMove says the
// queue may move it now, for usualFrom to answer by under the queue locks. Call it with none held.
func (e *Engine) withUsualRoom(ctx context.Context, where, arg string, mayMove func(pgx.Tx, run) (bool, error)) (context.Context, error) {
	var lacking []string // nil: not read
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
		usual, err := e.usualHosts(ctx, tx, hosts, r, ref, selected)
		if err != nil {
			return err
		}
		lacking = slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return slices.Contains(usual, h) })
		if lacking == nil {
			lacking = []string{}
		}
		return nil
	})
	if err != nil || lacking == nil {
		return ctx, err
	}
	return context.WithValue(ctx, usualRoomKey{}, lacking), nil
}

// usualFrom is hosts less those that withUsualRoom found usually to lack room. read is false, and hosts
// are as given, when it read nothing.
func usualFrom(ctx context.Context, hosts []string) (usual []string, read bool) {
	lacking, read := ctx.Value(usualRoomKey{}).([]string)
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return slices.Contains(lacking, h) }), read
}

// usuallyLacksRoom says why host is no host to move r to, whatever room it has now ("" when it is one):
// by the check that decides there and host's own limits, r would have had room there in less than
// usualRoomShare of the measured minutes of usualRoomWindow. What Intelligence's runs used in them counts
// as used.
func (e *Engine) usuallyLacksRoom(ctx context.Context, tx pgx.Tx, host string, r run, ref repoRef, selected bool) (string, error) {
	if box, err := IsDevbox(ctx, tx, host); err != nil || box {
		return "", err
	}
	repo := ref.dir
	if repo != "" { // host's own folder for it (admitting)
		places, err := loadRepoPlaces(ctx, tx, r.Account)
		if err != nil {
			return "", err
		}
		repo, _ = places.on(host, ref)
	}
	est, err := repositoryMemory(ctx, tx, r.Account, host, r.WorkflowID, repo, selected)
	if err != nil {
		return "", err
	}
	c, err := e.pastCapacity(ctx, tx, host, r.WorkflowID)
	if err != nil {
		return "", err
	}
	k := candidate{ID: r.ID, Memory: est.Bytes, Workflow: r.WorkflowID, Scheduled: r.Scheduled}
	now := e.Now()
	history, err := loadRecentMinutes(ctx, tx, host, now.Add(-usualRoomWindow), now)
	if err != nil {
		return "", err
	}
	var minutes, room, from int
	ceiling := c.m.MemCeiling
	for i, m := range history {
		for m.At.Sub(history[from].At) >= pressureHistory {
			from++
		}
		if !m.Complete {
			continue
		}
		minutes++
		c.m = minute{At: m.At, CPUs: m.CPUs, CPU: m.CPU, Load1: m.Load1, MemTotal: m.MemTotal, MemCeiling: ceiling, MemMin: m.MemAvailable, Complete: true}
		c.judge(history[from : i+1])
		if c.fits(k, false) == "" && !c.stoppedFor(k) {
			room++
		}
	}
	if minutes < usualRoomMinutes || float64(room) >= usualRoomShare*float64(minutes) {
		return "", nil
	}
	return fmt.Sprintf("had room for it in only %d of its last %d minutes", room, minutes), nil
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
