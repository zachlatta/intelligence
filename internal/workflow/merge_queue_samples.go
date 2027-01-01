package workflow

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

type trainSampling struct {
	active  sync.Map
	inspect sync.Map
	cleaned sync.Map // by host: when its old checkouts were last asked to go
	passes  sync.WaitGroup
	mu      sync.Mutex
	closed  bool // the server ends: nothing new starts
}

// spawn runs f as part of wg, unless the server ends. Passes and workers start each other, so without this
// one could start after WaitReleases had stopped waiting for its kind.
func (s *trainSampling) spawn(wg *sync.WaitGroup, f func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	wg.Go(f)
	return true
}

func (s *trainSampling) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

type trainSubject struct {
	k                     queueRepo
	id, member, resolving string
}

type trainQuestion struct {
	host string
	arg  hostclient.TrainInspection
}

type trainEvidence struct {
	trainSubject
	at, oldest      time.Time
	fingerprint     string
	answers         map[string]trainSample
	lease, from, to string
	branch          string
	commits         []string
}

// Read the history recorded when the worker checked this exact range.
// Old clients that supplied no history cannot prove a push obsolete.
func (v *trainEvidence) readWorkerLease(ctx context.Context, q rowQuerier, branch string) error {
	v.branch = branch
	return q.QueryRow(ctx, `SELECT l.id::text,l.worker_base,l.worker_head,
 (SELECT c.detail->'commits' FROM land_checks c WHERE c.run_id=l.worker_run_id
 AND c.base=l.worker_base AND c.head=l.worker_head AND c.outcome='land'
 AND c.detail->>'branch'=$2 AND c.created_at<=l.acquired_at ORDER BY c.id DESC LIMIT 1)
 FROM repo_land_leases l WHERE l.worker_run_id=$1 AND l.released_at IS NULL`, v.member, branch).
		Scan(&v.lease, &v.from, &v.to, &v.commits)
}

// The branch history excludes the reserved head. The reserved history
// must also exclude the branch tip, or a fast-forward may still succeed.
func (v trainEvidence) diverged(tip string) bool {
	history := v.answers["history"]
	return commitRe.MatchString(tip) && tip != v.from && history.Head == tip && history.Result == "pass" &&
		slices.Contains(v.commits, v.to) && !slices.Contains(v.commits, tip)
}

type evidenceKey struct{}

func evidence(ctx context.Context) trainEvidence {
	v, _ := ctx.Value(evidenceKey{}).(trainEvidence)
	return v
}

func (v trainEvidence) fresh(now time.Time) bool {
	return !now.Before(v.at) && now.Sub(v.at) <= 20*time.Second && !now.Before(v.oldest) && now.Sub(v.oldest) <= 15*time.Second
}

func (v trainEvidence) current() (string, error) {
	s := v.answers["current"]
	if s.Result != "pass" || s.Head == "" {
		return "", errNoObservation
	}
	return s.Head, nil
}

var errNoObservation = errors.New("waiting for fresh release evidence")

func (e *Engine) scheduleTrains(ctx context.Context, k queueRepo, a trainAuthority) error {
	if a.sampling == nil || a.lifetime == nil || a.workers == nil || a.lifetime.Err() != nil {
		return nil
	}
	a, gate, err := e.releases(ctx, e.p, k)
	if err != nil {
		return err
	}
	if gate != ReleasesLand {
		if err := e.quietTrains(ctx, k); err != nil {
			return err
		}
	}
	switch gate {
	case ReleasesOff:
		return e.tellTrains(ctx, k, a) // and no host is asked anything
	case ReleasesDraining:
	case ReleasesLand:
		if err := e.leaveLostHost(ctx, k, a); err != nil {
			return err
		}
		e.cleanHosts(k, a)
	}
	rows, err := e.p.Query(ctx, `SELECT id::text,release_phase,host FROM repo_merge_trains
 WHERE account_id=$1 AND repo=$2 AND state='releasing' ORDER BY created_at,id`, k.account, k.repo)
	if err != nil {
		return err
	}
	type task struct{ ID, Phase, Host string }
	active, err := pgx.CollectRows(rows, pgx.RowToStructByPos[task])
	if err != nil {
		return err
	}
	start := func(id, host string, poll bool) {
		a := a
		if on, ok := a.on(host); ok {
			a = on // a release stays with the host that has its checkout
		}
		key := trainSubject{k: k, id: id}
		if _, busy := a.sampling.active.LoadOrStore(key, true); busy {
			return
		}
		if !a.sampling.spawn(&a.sampling.passes, func() {
			defer a.sampling.active.Delete(key)
			work, cancel := context.WithTimeout(a.lifetime, 90*time.Second)
			defer cancel()
			sampled, err := e.sampleTrain(work, key, a)
			if err != nil {
				return
			}
			if poll {
				err = e.pollTrains(sampled, k, a)
			} else {
				err = e.advanceTrains(sampled, k, a)
			}
			e.refreshQueueStatus(work, k)
			if err != nil && work.Err() == nil && !errors.Is(err, errNoObservation) {
				log.Print("release reconciliation deferred")
			}
			if err := e.tellTrains(work, k, a); err != nil && work.Err() == nil {
				log.Print("release messages deferred")
			}
			if err := e.askTrainReviews(work, k); err != nil && work.Err() == nil {
				log.Print("release review requests deferred")
			}
		}) {
			a.sampling.active.Delete(key)
		}
	}
	var next task
	for _, t := range active {
		if t.Phase == "stopped" {
			e.watchStopped(k, a, t.ID)
		}
		switch t.Phase {
		case "reserved", "pushing", "uncertain", "deploying", "watching":
			start(t.ID, t.Host, true)
		default:
			if next.ID == "" {
				next = t
			}
		}
	}
	if gate == ReleasesLand {
		start(next.ID, next.Host, false)
	}
	return nil
}

// Compare the complete assignment, control history and observation cursor.
// A stop followed by a restart must not restore the validity of a sample.
func (v trainEvidence) identity(ctx context.Context, tx pgx.Tx) (string, error) {
	var data string
	err := tx.QueryRow(ctx, `SELECT jsonb_build_array(
 (SELECT to_jsonb(t) FROM repo_merge_trains t WHERE t.id=$3 AND t.account_id=$1 AND t.repo=$2),
 (SELECT jsonb_agg(to_jsonb(i) ORDER BY place) FROM repo_merge_train_items i WHERE train_id=$3),
 (SELECT jsonb_agg(jsonb_build_array(to_jsonb(q),to_jsonb(i),to_jsonb(d),r.host,r.workspace_id,r.step,r.runtime,r.orchestrator_id,c.generation)
 ORDER BY i.priority_rank NULLS LAST,q.id) FROM repo_land_requests q
 JOIN workflow_runs r ON r.id=q.run_id LEFT JOIN repo_queue_items i ON i.run_id=q.run_id
 LEFT JOIN containers c ON c.run_id=r.id AND c.current LEFT JOIN repo_deploy_verifications d ON d.land_request_id=q.id
 WHERE q.account_id=$1 AND q.repo=$2 AND (q.train_id=$3 OR q.run_id=$4 OR
 (q.train_id IS NULL AND q.handover IS NOT NULL AND q.status='landing' AND EXISTS
 (SELECT 1 FROM repo_merge_trains WHERE id=$3 AND release_phase IN ('assembling','checking'))))),
 (SELECT jsonb_agg(to_jsonb(l) ORDER BY l.id) FROM repo_land_leases l WHERE l.account_id=$1 AND l.repo=$2 AND
 (l.train_id=$3 OR l.worker_run_id=$4 OR l.id=$5) AND released_at IS NULL),
 (SELECT max(id) FROM repo_queue_events WHERE account_id=$1 AND repo=$2 AND kind<>'planned'),
 (SELECT jsonb_build_array(mode,file_mode,stopped) FROM repo_queue_settings WHERE account_id=$1 AND repo=$2),
 (SELECT jsonb_build_array(r.host,r.workspace_id,r.step,r.runtime,r.orchestrator_id,c.generation,
 (SELECT max(id) FROM signoff_changes WHERE run_id=r.id),
 (SELECT max(id) FROM workflow_run_events WHERE run_id=r.id AND kind IN
 ('train_paused','denied','ask','next','back','skip','done','fail','cancel','signoff_approved','signoff_auto')))
 FROM workflow_runs r LEFT JOIN containers c ON c.run_id=r.id AND c.current WHERE r.id=$4))::text`,
		v.k.account, v.k.repo, nullUUID(v.id), nullUUID(v.member), nullUUID(v.resolving)).Scan(&data)
	return runner.TrainDigest(data), err
}

func (e *Engine) freshTrain(ctx context.Context, tx pgx.Tx, sub trainSubject) error {
	v := evidence(ctx)
	if v.trainSubject != sub || v.fingerprint == "" {
		return errNoObservation
	}
	key, err := v.identity(ctx, tx)
	if err != nil {
		return err
	}
	if key != v.fingerprint || !v.fresh(e.Now()) {
		return errNoObservation
	}
	return nil
}

func (e *Engine) sampleMove(ctx context.Context, host, id string, m Move) (context.Context, error) {
	if m.Move == "back" {
		var reserved bool
		err := e.p.QueryRow(ctx, "SELECT EXISTS(SELECT FROM repo_land_leases WHERE worker_run_id=$1 AND released_at IS NULL)", id).Scan(&reserved)
		if err != nil || !reserved {
			return ctx, err
		}
	}
	var k queueRepo
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1 AND r.host=$2", id, host))
		if err != nil {
			return err
		}
		if m.Train && (serviceMoveFrom(ctx) || r.Orchestrator == "" || r.Orchestrator != callerAgentIDFrom(ctx)) {
			return conflict("Only the current orchestrator may hand over a train change.")
		}
		k, err = e.workerRepo(ctx, tx, r)
		return err
	})
	if err != nil {
		return ctx, err
	}
	a, gate, err := e.releases(ctx, e.p, k)
	if err != nil || gate == ReleasesOff {
		return ctx, err
	}
	if a.container {
		if e.Delivery.Branch == nil {
			return ctx, nil
		}
		sub := trainSubject{k: k, member: id}
		if m.Move == "back" {
			return e.sampleWorkerHistory(ctx, sub, a.branchName(), "")
		}
		if m.Move == "land" && m.Check != nil && m.Check.Branch == a.branchName() && commitRe.MatchString(m.Check.Base) {
			return e.sampleWorkerHistory(ctx, sub, m.Check.Branch, m.Check.Base)
		}
		return ctx, nil
	}
	a, found, err := e.onlineHost(ctx, e.p, k, a)
	if err != nil || !found {
		return ctx, err
	}
	return e.sampleTrain(ctx, trainSubject{k: k, member: id}, a)
}

// Container releases have no permanent host to answer the history question.
// Read the complete range from the reservation's base to the newly fetched
// branch tip before taking locks. An incomplete or stale read proves nothing.
func (e *Engine) sampleWorkerHistory(ctx context.Context, sub trainSubject, branch, tip string) (context.Context, error) {
	v := trainEvidence{trainSubject: sub, at: e.Now()}
	err := v.readWorkerLease(ctx, e.p, branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return ctx, nil
	}
	if err != nil || tip == v.from || len(v.commits) == 0 {
		return ctx, err
	}
	work, cancel := context.WithTimeout(ctx, deliveryReadTime)
	defer cancel()
	if tip == "" {
		// A direct back did not fetch the branch in the worktree.
		current, err := e.Delivery.Branch(work, sub.k.repo, branch, v.from, v.to)
		if err != nil || current.Contains || !commitRe.MatchString(current.Tip) || current.Tip == v.from {
			return ctx, nil
		}
		tip = current.Tip
	}
	b, err := e.Delivery.Branch(work, sub.k.repo, branch, v.from, tip)
	if err != nil || !b.Contains || b.Tip != tip || len(b.Own) == 0 ||
		slices.ContainsFunc(b.Own, func(commit BranchCommit) bool { return commit.SHA == v.to }) {
		return ctx, nil
	}
	v.oldest = e.Now()
	v.answers = map[string]trainSample{"history": {Head: b.Tip, Result: "pass"}}
	return context.WithValue(ctx, evidenceKey{}, v), nil
}

func (e *Engine) sampleTrain(ctx context.Context, sub trainSubject, a trainAuthority) (context.Context, error) {
	work, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	v := trainEvidence{trainSubject: sub, answers: make(map[string]trainSample), at: e.Now()}
	questions := map[string]trainQuestion{}
	ask := func(key string, i hostclient.TrainInspection) {
		questions[key] = trainQuestion{a.host.Name, i}
	}
	check := func(sha, name string) {
		ask(sha+":"+name, hostclient.TrainInspection{Kind: "check", Head: sha, Check: name})
	}
	err := pgx.BeginTxFunc(work, e.p, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		v.fingerprint, err = v.identity(work, tx)
		if err != nil {
			return err
		}
		if sub.id == "" && sub.member == "" && sub.resolving == "" {
			return nil
		}
		ask("current", hostclient.TrainInspection{Kind: "current"})
		var members []string
		if sub.id != "" {
			rows, err := tx.Query(work, "SELECT "+releaseColumns+" FROM repo_merge_trains WHERE id=$1", sub.id)
			if err != nil {
				return err
			}
			t, err := pgx.CollectExactlyOneRow(rows, readRelease)
			if err != nil {
				return err
			}
			b := t.Build
			switch t.Phase {
			case "pushing", "uncertain", "deploying", "watching":
				ask("range", hostclient.TrainInspection{Kind: "range", Build: &b})
				ask("contains", hostclient.TrainInspection{Kind: "contains", Head: b.Train.Tip})
				for _, name := range b.Post {
					ask("post:"+name, hostclient.TrainInspection{Kind: "check", Head: b.Train.Tip, Check: name})
				}
				return nil
			case "stopped":
				delete(questions, "current")
				return nil
			}
			if b.Train.Tip != "" {
				check(b.Train.Tip, "setup")
				for _, it := range b.Train.Items {
					if it.SecondReview {
						check(b.Train.Tip, "review:"+it.RunID)
					}
				}
			}
			rows, err = tx.Query(work, `SELECT q.run_id::text FROM repo_land_requests q LEFT JOIN repo_queue_items i ON i.run_id=q.run_id
 WHERE q.account_id=$1 AND q.repo=$2 AND q.status='landing' AND q.handover IS NOT NULL
 AND (q.train_id=$3 OR (q.train_id IS NULL AND $4)) ORDER BY i.priority_rank NULLS LAST,q.id LIMIT $5`,
				sub.k.account, sub.k.repo, sub.id, t.Attempt == 1 && (t.Phase == "assembling" || t.Phase == "checking"), maxQueueItems)
			if err != nil {
				return err
			}
			members, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
		} else if sub.member != "" {
			members = []string{sub.member}
			err = v.readWorkerLease(work, tx, a.branchName())
			if err == nil {
				ask("history", hostclient.TrainInspection{Kind: "history", Base: v.from, Head: v.to})
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else if err := v.askOfStopped(work, tx, ask); err != nil {
			return err
		}
		for _, id := range members {
			r, err := scanRun(tx.QueryRow(work, runSelect+"WHERE r.id=$1", id))
			if err != nil {
				return err
			}
			i := hostclient.TrainInspection{Kind: "member", RunID: id, Workspace: r.WorkspaceID}
			if r.Runtime == RuntimeContainer {
				i.Workspace = ""
				if err := tx.QueryRow(work, "SELECT coalesce(max(generation),0) FROM containers WHERE run_id=$1 AND current", id).Scan(&i.Generation); err != nil {
					return err
				}
			}
			questions["member:"+id] = trainQuestion{r.Host, i}
			var sha string
			if err := tx.QueryRow(work, "SELECT coalesce((SELECT sha FROM signoff_changes WHERE run_id=$1 ORDER BY id DESC LIMIT 1),'')", id).Scan(&sha); err != nil {
				return err
			}
			if r.Step >= 0 && r.Step < len(r.Def.Steps) {
				for _, j := range gatesBefore(r.Def, r.Step) {
					check(sha, "gate:"+id+":"+r.Def.Steps[j].ID)
				}
			}
		}
		return nil
	})
	if err != nil {
		return ctx, err
	}
	if sub.id != "" && a.signer != nil {
		if ok, err := e.trainOnline(work, e.p, sub.k, a); err != nil {
			return ctx, err
		} else if !ok {
			clear(questions) // still process expirations, without sending inspections
		}
	}
	if err := e.answerTrain(work, a, &v, questions); err != nil {
		return ctx, err
	}
	var mu sync.Mutex
	var group sync.WaitGroup
	slots := make(chan struct{}, 12)
	for key, q := range questions {
		group.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-work.Done():
				return
			}
			var s trainSample
			if a.signer != nil {
				s = e.inspectTrain(work, sub.k, a, q)
			} else {
				s = a.localSample(work, key, q.arg, e.Now)
			}
			now := e.Now()
			if s.At.IsZero() || s.At.After(now) || now.Sub(s.At) > 15*time.Second {
				s = trainSample{Result: "unknown", At: now}
			}
			mu.Lock()
			defer mu.Unlock()
			v.answers[key] = s
			if v.oldest.IsZero() || s.At.Before(v.oldest) {
				v.oldest = s.At
			}
		})
	}
	group.Wait()
	if v.oldest.IsZero() {
		v.oldest = v.at
	}
	return context.WithValue(ctx, evidenceKey{}, v), nil
}

func (a trainAuthority) localSample(ctx context.Context, key string, i hostclient.TrainInspection, now func() time.Time) trainSample {
	s := trainSample{Result: "unknown"}
	switch i.Kind {
	case "member":
		if a.head != nil {
			s.Head = a.head(ctx, i.RunID)
			s.Result = "pass"
		}
	case "check":
		if strings.HasPrefix(key, "post:") && a.observe != nil {
			return a.observe(ctx, i.Head, i.Check)
		}
		if a.probe != nil {
			s.Head, s.Result = a.probe(ctx, i.Head, i.Check)
		}
	case "current", "history":
		head, err := a.host.Current(ctx)
		if err == nil && (i.Kind == "current" || a.host.ExcludesPush(ctx, i.Base, i.Head, head)) {
			s.Head, s.Result = head, "pass"
		}
	case "contains":
		head, err := a.host.Current(ctx)
		if err == nil {
			err = a.host.ContainsPush(ctx, i.Head, head)
			s.Head = head
			if err == nil {
				s.Result = "pass"
			} else if errors.Is(err, runner.ErrTrainMismatch) {
				s.Result = "fail"
			}
		}
	case "range":
		if i.Build != nil {
			s.Head = i.Build.Train.Tip
			err := a.host.CheckRange(ctx, *i.Build)
			if err == nil {
				s.Result = "pass"
			} else if errors.Is(err, runner.ErrTrainMismatch) {
				s.Result = "fail"
			}
		}
	}
	s.At = now()
	return s
}
