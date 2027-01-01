// Package box owns workspace lifetimes. A terminal and a credential each
// have shorter lifetimes than the disk they give access to.
package box

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

type Store struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

type Actor = Personal

// Personal identifies an owner authenticated with a permanent host key.
type Personal struct {
	Account int64
	Host    string
}
type Key struct {
	ID         string
	Generation int
}
type Spec struct{ Request, Repo, Branch, Image string }
type Status struct {
	Key
	Repo, Branch, Image, Host, Phase, Reason, Manifest string
	Terminals                                          []string
	LastActivity                                       time.Time
	Stopped, Warned, Reminder                          *time.Time
}

var ErrConflict = errors.New("box state changed or operation unavailable")

const projection = `SELECT b.id::text,b.generation,b.repo,b.branch,b.image,coalesce(p.host,''),b.phase,p.queue_reason,
 coalesce(b.snapshot_meta->>'manifest',''),ARRAY(SELECT t.id::text FROM box_terminals t WHERE t.box_id=b.id AND t.generation=b.generation AND t.state<>'exited' ORDER BY t.attached_at),
 b.last_activity_at,b.stopped_at,b.idle_warned_at,b.reminder_sent_at
 FROM boxes b JOIN box_placements p ON p.box_id=b.id WHERE b.account_id=$1 AND b.owner_kind='personal'`

func scan(row pgx.Row) (b Status, err error) {
	err = row.Scan(&b.ID, &b.Generation, &b.Repo, &b.Branch, &b.Image, &b.Host, &b.Phase, &b.Reason, &b.Manifest, &b.Terminals, &b.LastActivity, &b.Stopped, &b.Warned, &b.Reminder)
	return
}

func (s Store) List(ctx context.Context, a Actor) ([]Status, error) {
	rows, err := s.DB.Query(ctx, projection+" AND b.deleted_at IS NULL ORDER BY b.created_at DESC", a.Account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Status, error) { return scan(row) })
}

func (s Store) Status(ctx context.Context, a Actor, id string) (Status, error) {
	return scan(s.DB.QueryRow(ctx, projection+" AND b.id=$2", a.Account, id))
}

func record(ctx context.Context, tx pgx.Tx, a Actor, b Status, action string) error {
	_, err := tx.Exec(ctx, `INSERT INTO box_events(account_id,box_id,generation,caller_host,target_host,action,result)
 VALUES($1,$2,$3,$4,$5,$6,'ok')`, a.Account, b.ID, b.Generation, a.Host, b.Host, action)
	if err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{AccountID: audit.AccountID(a.Account), Action: "box." + action, ObjectType: "box", ObjectID: b.ID, Summary: map[string]any{"caller_host": a.Host, "target_host": b.Host, "generation": b.Generation}})
}

// Create never reopens a request, even after removal. A later retry may
// resolve a different latest image, but the original pin still stands.
func (s Store) Create(ctx context.Context, a Actor, c Spec) (b Status, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var id string
		now := s.Now()
		err := tx.QueryRow(ctx, `INSERT INTO boxes(account_id,owner_kind,request_id,repo,branch,image,created_by_host,created_at,last_activity_at)
 VALUES($1,'personal',$2,$3,$4,$5,$6,$7,$7) ON CONFLICT(account_id,request_id) DO NOTHING RETURNING id::text`,
			a.Account, c.Request, c.Repo, c.Branch, c.Image, a.Host, now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			b, err = scan(tx.QueryRow(ctx, projection+" AND b.request_id=$2 AND b.created_by_host=$3", a.Account, c.Request, a.Host))
			if err == nil && (b.Repo != c.Repo || b.Branch != c.Branch || b.Phase == "deleted") {
				return ErrConflict
			}
			return err
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "INSERT INTO box_placements(account_id,box_id) VALUES($1,$2)", a.Account, id); err != nil {
			return err
		}
		if err = place(ctx, tx, a.Account, id, now); err != nil {
			return err
		}
		b, err = scan(tx.QueryRow(ctx, projection+" AND b.id=$2", a.Account, id))
		if err != nil {
			return err
		}
		return record(ctx, tx, a, b, "create")
	})
	return
}

func place(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) error {
	host, err := scheduler.PlaceBox(ctx, tx, account, id, now)
	if err != nil || host == "" {
		return err
	}
	var gen int
	if err = tx.QueryRow(ctx, `INSERT INTO shell_sessions(account_id,box_id,generation,host,repo_url,image)
 SELECT account_id,id,generation,$2,repo,image FROM boxes WHERE id=$1 AND owner_kind='personal' RETURNING generation`, id, host).Scan(&gen); err != nil {
		return err
	}
	name, err := runner.ContainerName(id, gen)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO box_containers(account_id,box_id,generation,host,container_id,phase)
 VALUES($1,$2,$3,$4,$5,'starting') ON CONFLICT(box_id) DO UPDATE SET generation=$3,host=$4,container_id=$5,
 phase='starting',created_at=now(),updated_at=now(),paseo_health='',telemetry='{}'`, account, id, gen, host, name)
	return err
}

type change func(pgx.Tx, Status) error

func (s Store) change(ctx context.Context, a Actor, k Key, action string, apply change) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := scan(tx.QueryRow(ctx, projection+" AND b.id=$2 AND b.generation=$3 AND (b.deleted_at IS NULL OR $4) FOR UPDATE OF b", a.Account, k.ID, k.Generation, action == "remove"))
		if err != nil {
			return err
		}
		if action == "remove" && (b.Phase == "deleted" || b.Phase == "removing") {
			return nil
		}
		if err = apply(tx, b); err != nil {
			return err
		}
		if action == "" {
			return nil
		}
		return record(ctx, tx, a, b, action)
	})
}

func stop(ctx context.Context, tx pgx.Tx, b Status, now time.Time) error {
	switch b.Phase {
	case "stopped", "stopping":
		return nil
	case "queued", "starting", "running", "failed", "lost":
	default:
		return ErrConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE shell_sessions SET ended_at=$2,end_reason='exit' WHERE box_id=$1 AND ended_at IS NULL`, b.ID, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE boxes SET desired_state='stopped',phase=CASE WHEN phase='queued' AND $3 THEN 'stopped' ELSE 'stopping' END,
 stopped_at=$2,updated_at=$2 WHERE id=$1`, b.ID, now, b.Host == "")
	return err
}

func (s Store) Stop(ctx context.Context, a Actor, k Key) error {
	return s.change(ctx, a, k, "stop", func(tx pgx.Tx, b Status) error { return stop(ctx, tx, b, s.Now()) })
}

func (s Store) Resume(ctx context.Context, a Actor, k Key) error {
	return s.change(ctx, a, k, "resume", func(tx pgx.Tx, b Status) error {
		if b.Phase != "stopped" {
			return ErrConflict
		}
		now := s.Now()
		_, err := tx.Exec(ctx, `UPDATE boxes SET generation=generation+1,desired_state='running',phase='queued',last_activity_at=$2,
 updated_at=$2,stopped_at=NULL,reminder_sent_at=NULL,idle_warned_at=NULL,snapshot_meta='{}',recovery_status='' WHERE id=$1`, b.ID, now)
		if err != nil {
			return err
		}
		return place(ctx, tx, a.Account, k.ID, now)
	})
}

// Delete requests an exact manifest match. The host checks it again on
// quiescent storage before acknowledging deletion.
func (s Store) Delete(ctx context.Context, a Actor, k Key, manifest string) error {
	return s.change(ctx, a, k, "remove", func(tx pgx.Tx, b Status) error {
		if b.Phase != "stopped" || b.Host != "" && (manifest == "" || manifest != b.Manifest) {
			return ErrConflict
		}
		_, err := tx.Exec(ctx, `UPDATE boxes SET desired_state='deleted',updated_at=$2,
 phase=CASE WHEN $3 THEN 'deleted' ELSE 'removing' END,deleted_at=CASE WHEN $3 THEN $2::timestamptz END WHERE id=$1`, k.ID, s.Now(), b.Host == "")
		return err
	})
}

func (s Store) Attach(ctx context.Context, a Actor, k Key, term string) (string, error) {
	return s.connect(ctx, a, k, term, "attach")
}

func (s Store) Exec(ctx context.Context, a Actor, k Key) (string, error) {
	return s.connect(ctx, a, k, "", "exec")
}

func (s Store) connect(ctx context.Context, a Actor, k Key, term, action string) (string, error) {
	err := s.change(ctx, a, k, action, func(tx pgx.Tx, b Status) error {
		if b.Phase != "running" {
			return ErrConflict
		}
		now := s.Now()
		if _, err := tx.Exec(ctx, "UPDATE boxes SET last_activity_at=$2,idle_warned_at=NULL WHERE id=$1", k.ID, now); err != nil {
			return err
		}
		if term != "" {
			return tx.QueryRow(ctx, `UPDATE box_terminals SET state='attached',caller_host=$4,attached_at=$5,last_activity_at=$5,detached_at=NULL
 WHERE id=$1 AND box_id=$2 AND generation=$3 AND state='detached' RETURNING id::text`, term, k.ID, k.Generation, a.Host, now).Scan(&term)
		}
		return tx.QueryRow(ctx, `INSERT INTO box_terminals(account_id,box_id,generation,caller_host,state,attached_at,last_activity_at)
 VALUES($1,$2,$3,$4,'attached',$5,$5) RETURNING id::text`, a.Account, k.ID, k.Generation, a.Host, now).Scan(&term)
	})
	return term, err
}

func (s Store) Detach(ctx context.Context, a Actor, k Key, term string, exit *int) error {
	return s.change(ctx, a, k, "detach", func(tx pgx.Tx, b Status) error {
		now := s.Now()
		tag, err := tx.Exec(ctx, `UPDATE box_terminals SET state=CASE WHEN $5::integer IS NULL THEN 'detached' ELSE 'exited' END,
 exit_code=$5,detached_at=$6,last_activity_at=$6 WHERE id=$1 AND box_id=$2 AND generation=$3 AND caller_host=$4 AND state='attached'`,
			term, k.ID, k.Generation, a.Host, exit, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		_, err = tx.Exec(ctx, "UPDATE boxes SET last_activity_at=$2,idle_warned_at=NULL WHERE id=$1", b.ID, now)
		return err
	})
}
