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
	runID string
	Key
	Repo, Branch, Image, Host, Phase, Reason, Manifest string
	Terminals                                          []string
	LastActivity                                       time.Time
	Stopped, Warned, Reminder                          *time.Time
}

var ErrConflict = errors.New("box state changed or operation unavailable")

const projection = `SELECT b.id::text,b.generation,b.repo,b.branch,b.image,coalesce(p.host,''),b.phase,p.queue_reason,coalesce(b.run_id::text,''),
 coalesce(b.snapshot_meta->>'manifest',''),ARRAY(SELECT t.id::text FROM box_terminals t WHERE t.box_id=b.id AND t.generation=b.generation AND t.state<>'exited' ORDER BY t.attached_at),
 b.last_activity_at,b.stopped_at,b.idle_warned_at,b.reminder_sent_at
 FROM boxes b JOIN box_placements p ON p.box_id=b.id WHERE b.account_id=$1 AND b.owner_kind=$2 AND coalesce(b.run_id::text,'')=$3`

func scan(row pgx.Row) (b Status, err error) {
	err = row.Scan(&b.ID, &b.Generation, &b.Repo, &b.Branch, &b.Image, &b.Host, &b.Phase, &b.Reason, &b.runID, &b.Manifest, &b.Terminals, &b.LastActivity, &b.Stopped, &b.Warned, &b.Reminder)
	return
}

func (s Store) List(ctx context.Context, o Owner) ([]Status, error) {
	a := o.binding()
	rows, err := s.DB.Query(ctx, projection+" AND b.deleted_at IS NULL ORDER BY b.created_at DESC", a.Account, a.kind, a.runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Status, error) { return scan(row) })
}

func (s Store) Status(ctx context.Context, o Owner, id string) (Status, error) {
	a := o.binding()
	return scan(s.DB.QueryRow(ctx, projection+" AND b.id=$4", a.Account, a.kind, a.runID, id))
}

func record(ctx context.Context, tx pgx.Tx, a binding, b Status, action string) error {
	_, err := tx.Exec(ctx, `INSERT INTO box_events(account_id,box_id,generation,caller_host,target_host,action,result)
 VALUES($1,$2,$3,$4,$5,$6,'ok')`, a.Account, b.ID, b.Generation, a.Host, b.Host, action)
	if err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{AccountID: audit.AccountID(a.Account), Action: "box." + action, ObjectType: "box", ObjectID: b.ID, Summary: map[string]any{"caller_host": a.Host, "target_host": b.Host, "generation": b.Generation}})
}

// Create never reopens a request, even after removal. A later retry may
// resolve a different latest image, but the original pin still stands.
func (s Store) Create(ctx context.Context, o Owner, c Spec) (b Status, err error) {
	a := o.binding()
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		host, err := a.admittedHost(ctx, tx)
		if err != nil {
			return err
		}
		a.Host = host
		var id string
		now := s.Now()
		err = tx.QueryRow(ctx, `INSERT INTO boxes(account_id,owner_kind,request_id,repo,branch,image,created_by_host,created_at,last_activity_at,run_id)
 VALUES($1,$8,$2,$3,$4,$5,$6,$7,$7,NULLIF($9,'')::uuid) ON CONFLICT(account_id,request_id) DO NOTHING RETURNING id::text`,
			a.Account, c.Request, c.Repo, c.Branch, c.Image, a.Host, now, a.kind, a.runID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			b, err = scan(tx.QueryRow(ctx, projection+" AND b.request_id=$4 AND b.created_by_host=$5", a.Account, a.kind, a.runID, c.Request, a.Host))
			if err == nil && (b.Repo != c.Repo || b.Branch != c.Branch || b.Phase == "deleted" || (a.kind == "workflow" && b.Image != c.Image)) {
				return ErrConflict
			}
			return err
		}
		if err != nil {
			return err
		}
		if err = a.place(ctx, tx, id, now); err != nil {
			return err
		}
		b, err = scan(tx.QueryRow(ctx, projection+" AND b.id=$4", a.Account, a.kind, a.runID, id))
		if err != nil {
			return err
		}
		return record(ctx, tx, a, b, "create")
	})
	return
}

func (a binding) place(ctx context.Context, tx pgx.Tx, id string, now time.Time) error {
	var gen int
	var err error
	account, host := a.Account, a.Host
	if a.kind == "workflow" {
		gen, err = a.placeWorkflow(ctx, tx, id)
		if err != nil {
			return err
		}
	} else {
		if _, err = tx.Exec(ctx, "INSERT INTO box_placements(account_id,box_id) VALUES($1,$2) ON CONFLICT(box_id) DO NOTHING", account, id); err != nil {
			return err
		}
		host, err = scheduler.PlaceBox(ctx, tx, account, id, now)
		if err != nil || host == "" {
			return err
		}
		if err = tx.QueryRow(ctx, `INSERT INTO shell_sessions(account_id,box_id,generation,host,repo_url,image)
 SELECT account_id,id,generation,$2,repo,image FROM boxes WHERE id=$1 AND owner_kind='personal' RETURNING generation`, id, host).Scan(&gen); err != nil {
			return err
		}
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

func (s Store) change(ctx context.Context, a binding, k Key, action string, apply change) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Serialize workflow transitions with credential minting, always
		// locking the run before its box.
		if a.kind == "workflow" {
			if _, err := tx.Exec(ctx, "SELECT id FROM workflow_runs WHERE id=$1 AND account_id=$2 FOR UPDATE", a.runID, a.Account); err != nil {
				return err
			}
		}
		b, err := scan(tx.QueryRow(ctx, projection+" AND b.id=$4 AND b.generation=$5 AND (b.deleted_at IS NULL OR $6) FOR UPDATE OF b", a.Account, a.kind, a.runID, k.ID, k.Generation, action == "remove"))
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
	if b.runID != "" {
		if _, err := tx.Exec(ctx, `UPDATE run_credentials SET revoked_at=$3,revoke_reason='container_exit' WHERE run_id=$1 AND generation=$2 AND revoked_at IS NULL AND container_id=(SELECT container_id FROM box_containers WHERE box_id=$4)`, b.runID, b.Generation, now, b.ID); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE shell_sessions SET ended_at=$2,end_reason='exit' WHERE box_id=$1 AND ended_at IS NULL`, b.ID, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE boxes SET desired_state='stopped',phase=CASE WHEN phase='queued' AND $3 THEN 'stopped' ELSE 'stopping' END,
 stopped_at=$2,updated_at=$2 WHERE id=$1`, b.ID, now, b.Host == "")
	return err
}

func (s Store) Stop(ctx context.Context, o Owner, k Key) error {
	a := o.binding()
	return s.change(ctx, a, k, "stop", func(tx pgx.Tx, b Status) error { return stop(ctx, tx, b, s.Now()) })
}

func (s Store) Resume(ctx context.Context, o Owner, k Key) error {
	a := o.binding()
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
		host, err := a.admittedHost(ctx, tx)
		if err != nil {
			return err
		}
		a.Host = host
		return a.place(ctx, tx, k.ID, now)
	})
}

// Delete requests an exact manifest match. The host checks it again on
// quiescent storage before acknowledging deletion.
func (s Store) Delete(ctx context.Context, o Owner, k Key, manifest string) error {
	a := o.binding()
	return s.change(ctx, a, k, "remove", func(tx pgx.Tx, b Status) error {
		if b.Phase != "stopped" || b.Host != "" && (manifest == "" || manifest != b.Manifest) {
			return ErrConflict
		}
		_, err := tx.Exec(ctx, `UPDATE boxes SET desired_state='deleted',updated_at=$2,
 phase=CASE WHEN $3 THEN 'deleted' ELSE 'removing' END,deleted_at=CASE WHEN $3 THEN $2::timestamptz END WHERE id=$1`, k.ID, s.Now(), b.Host == "")
		return err
	})
}

func (s Store) Attach(ctx context.Context, o Owner, k Key, term string) (string, error) {
	a := o.binding()
	if a.kind != "personal" {
		return "", ErrConflict
	}
	return s.connect(ctx, a, k, term, "attach")
}

func (s Store) Exec(ctx context.Context, o Owner, k Key) (string, error) {
	a := o.binding()
	return s.connect(ctx, a, k, "", "exec")
}

func (s Store) connect(ctx context.Context, a binding, k Key, term, action string) (string, error) {
	err := s.change(ctx, a, k, action, func(tx pgx.Tx, b Status) error {
		if b.runID != "" {
			if host, err := a.admittedHost(ctx, tx); err != nil || host != b.Host {
				return ErrConflict
			}
		}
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

func (s Store) Detach(ctx context.Context, o Owner, k Key, term string, exit *int) error {
	a := o.binding()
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
