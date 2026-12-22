package devbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Create runs for minutes in one server process, and every deploy replaces that process. So the
// process running it holds a lease on the row (create_lease_until, renewed under its
// create_token). When it shuts down it hands the box over: Create stops, the server is kept, and
// the lease ends at once. When it dies, the lease runs out. Either way the next reconcile, in
// whichever process, claims the row and resumes it (resumeInterrupted).
//
// Leases are timed by the database's clock, never Reconciler.Now.
const (
	createLease      = time.Minute
	createLeaseRenew = 10 * time.Second
	// createLeaseGiveUp: a process that has not managed to renew for this long stops its Create,
	// before another one may take the box over.
	createLeaseGiveUp = 45 * time.Second
)

// ErrHandover ends a Create whose process is shutting down or lost its lease. The box is not
// failed and its server is kept: another process resumes it. It is the cause of Create's context
// (context.Cause), and a Provider returns it when it stopped for that reason.
var ErrHandover = errors.New("devbox provisioning handed over to another server process")

func handedOver(ctx context.Context) bool { return errors.Is(context.Cause(ctx), ErrHandover) }

// Resume is what an interrupted Create had reached. Zero: nothing was ordered.
type Resume struct {
	OrderID            string // the order placed
	ProviderInstanceID string // the server it delivered, once known
	IP                 string
}

// createJob is what Create needs beyond the instance row.
type createJob struct {
	prov      Provider
	spec      Spec
	hostKey   string
	spendCap  float64
	hardUntil time.Time
	token     string // this Create's create_token
	resume    Resume
}

// newHostKey mints a box's Intelligence host key and the hash host_keys keeps of it: the key
// itself goes only to the provider, which installs it on the box.
func newHostKey() (key, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	key = "ibk_" + base64.RawURLEncoding.EncodeToString(b[:])
	clear(b[:])
	sum := sha256.Sum256([]byte(key))
	return key, hex.EncodeToString(sum[:]), nil
}

// Running reports whether Run has started (for tests).
func (r *Reconciler) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runCtx != nil
}

// Drain waits, up to timeout, for every background Create to end: at shutdown, for each to hand
// its box over. False: some had not, and their leases run out instead.
func (r *Reconciler) Drain(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { r.provisions.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// background runs create under the reconciler's own context; done, if set, gets its outcome.
func (r *Reconciler) background(base context.Context, inst Instance, job createJob, done func(Instance, error)) {
	r.provisions.Add(1)
	go func() {
		defer r.provisions.Done()
		out, err := r.create(base, inst, job)
		if err != nil {
			log.Printf("devbox: provisioning %s (%s): %v", inst.HostName, inst.ID, err)
		}
		if done != nil {
			done(out, err)
		}
	}()
}

// holdLease renews the Create's lease until stop, and returns the context Create runs under: base
// ending, or the lease being lost, ends it with ErrHandover.
func (r *Reconciler) holdLease(base context.Context, id, token string) (ctx context.Context, stop func()) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(base))
	unhook := context.AfterFunc(base, func() { cancel(ErrHandover) })
	every := orDefault(r.LeaseRenewEvery, createLeaseRenew)
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		renewed := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			rctx, rcancel := context.WithTimeout(ctx, createLeaseRenew)
			tag, err := r.DB.Exec(rctx, `UPDATE devbox_instances SET create_lease_until = now() + $3::interval
				WHERE id = $1 AND create_token = $2 AND create_lease_until IS NOT NULL`, id, token, createLease)
			rcancel()
			switch {
			case err == nil && tag.RowsAffected() == 1:
				renewed = time.Now()
			case err == nil:
				cancel(ErrHandover) // taken over
				return
			case time.Since(renewed) > createLeaseGiveUp:
				cancel(ErrHandover)
				return
			}
		}
	}()
	return ctx, func() { unhook(); cancel(context.Canceled) }
}

// create orders the box from its provider, or resumes that. If Create fails, the instance is
// marked failed and its ephemeral hosts and host_keys rows go: no box will ever sign in with that
// key. If it was handed over instead, the row stays as it is and its lease ends.
func (r *Reconciler) create(base context.Context, inst Instance, job createJob) (Instance, error) {
	lctx, stop := r.holdLease(base, inst.ID, job.token)
	defer stop()
	// Create must finish before the reconciler's provisioning timeout, which counts from the row's
	// creation, tears the row down.
	left := ProvisionTimeout(job.spec.Provider) - ProvisionMargin - max(r.now().Sub(inst.CreatedAt), 0)
	ctx, cancel := context.WithTimeout(lctx, left)
	defer cancel()

	ref, err := r.createWith(ctx, inst, job)
	// Recorded even when ctx ended (that may be why Create stopped).
	fctx, fcancel := freshCtx(base)
	defer fcancel()
	if errors.Is(err, ErrHandover) || err != nil && handedOver(ctx) && errors.Is(err, context.Canceled) {
		// Before an order was recorded nothing was bought, so the resume starts from scratch.
		if _, rerr := r.DB.Exec(fctx, `UPDATE devbox_instances SET create_lease_until = now(),
			step = CASE WHEN provider_order_id = '' AND provider_instance_id = '' THEN '' ELSE step END
			WHERE id = $1 AND create_token = $2 AND create_lease_until IS NOT NULL`, inst.ID, job.token); rerr != nil {
			log.Printf("devbox: handing %s over (its lease runs out instead): %v", inst.HostName, rerr)
		}
		if !errors.Is(err, ErrHandover) {
			err = fmt.Errorf("%w: %w", ErrHandover, err)
		}
		return Instance{}, err
	}
	if err != nil {
		if ferr := r.failProvision(fctx, inst, job.token, err); ferr != nil {
			return Instance{}, fmt.Errorf("%w (recording the failure: %v)", err, ferr)
		}
		return Instance{}, err
	}
	if _, err := r.DB.Exec(fctx, `UPDATE devbox_instances
		SET provider_instance_id = $2,
		    provider_ip = $3,
		    ssh_host_key = CASE WHEN $4 <> '' THEN $4 ELSE ssh_host_key END,
		    ssh_fingerprint = CASE WHEN $5 <> '' THEN $5 ELSE ssh_fingerprint END,
		    ssh_authorized_keys_synced_at = CASE WHEN $6 THEN coalesce(ssh_authorized_keys_synced_at, $7) ELSE ssh_authorized_keys_synced_at END,
		    create_lease_until = NULL
		WHERE id = $1 AND create_token = $8`,
		inst.ID, ref.ProviderInstanceID, ref.IP, ref.SSHHostKey, ref.SSHFingerprint, ref.keysInstalled, r.now(), job.token); err != nil {
		return Instance{}, err
	}
	inst.ProviderInstanceID = ref.ProviderInstanceID
	inst.ProviderIP = ref.IP
	return inst, nil
}

// createdRef is Create's server, and whether the fleet's SSH keys were installed on it.
type createdRef struct {
	InstanceRef
	keysInstalled bool
}

func (r *Reconciler) createWith(ctx context.Context, inst Instance, job createJob) (createdRef, error) {
	// every box of the account presents the same synthetic device to the providers
	ids, err := r.DeviceIDs(ctx, inst.AccountID)
	if err != nil {
		return createdRef{}, fmt.Errorf("the account's devbox device ids: %w", err)
	}
	authKeys, err := r.fleetAuthorizedKeys(ctx, inst.AccountID)
	if err != nil {
		return createdRef{}, fmt.Errorf("fleet ssh authorized keys: %w", err)
	}
	models, err := r.fleetClaudeModels(ctx, inst.AccountID)
	if err != nil {
		return createdRef{}, fmt.Errorf("the fleet's claude models: %w", err)
	}
	ref, err := r.createAt(ctx, job.prov, inst, job.token, CreateReq{
		DevboxID:          inst.ID,
		HostName:          inst.HostName,
		Spec:              job.spec,
		HardExpiresAt:     job.hardUntil,
		SpendCapUSD:       job.spendCap,
		HostKey:           job.hostKey,
		DeviceIDs:         ids,
		SSHAuthorizedKeys: authKeys,
		ClaudeModels:      models,
		Resume:            job.resume,
	})
	return createdRef{ref, len(authKeys) > 0}, err
}

// createAt asks prov to create the box req describes, recording its steps, its order and, once
// delivered, its server on inst's row.
func (r *Reconciler) createAt(ctx context.Context, prov Provider, inst Instance, token string, req CreateReq) (InstanceRef, error) {
	req.OnStep = func(ctx context.Context, step, detail string) {
		if err := r.recordStep(ctx, inst.ID, step, detail); err != nil && ctx.Err() == nil {
			log.Printf("devbox: recording step %s of %s: %v", step, inst.HostName, err)
		}
	}
	req.OnOrderPlaced = func(ctx context.Context, orderID string) error {
		tag, err := r.DB.Exec(ctx, `UPDATE devbox_instances SET provider_order_id = $2 WHERE id = $1`, inst.ID, orderID)
		if err == nil && tag.RowsAffected() != 1 {
			err = fmt.Errorf("devbox %s has no row", inst.ID)
		}
		return err
	}
	req.OnOrdered = func(ctx context.Context, ref InstanceRef) error {
		tag, err := r.DB.Exec(ctx, `UPDATE devbox_instances SET provider_instance_id = $2, provider_ip = $3, state = 'bootstrapping'
			WHERE id = $1 AND create_token = $4 AND state IN ('provisioning', 'bootstrapping')`, inst.ID, ref.ProviderInstanceID, ref.IP, token)
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		var taken bool
		if err := r.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM devbox_instances
			WHERE id = $1 AND create_token <> $2 AND state IN ('provisioning', 'bootstrapping'))`, inst.ID, token).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrHandover // the server is the new owner's now
		}
		return fmt.Errorf("devbox %s is no longer provisioning", inst.ID)
	}
	req.OnInstalled = func(ctx context.Context, sshHostKey, sshFingerprint string) {
		if sshHostKey == "" {
			return
		}
		if _, err := r.DB.Exec(ctx, `UPDATE devbox_instances
			SET ssh_host_key = $2, ssh_fingerprint = $3
			WHERE id = $1 AND state IN ('provisioning', 'bootstrapping', 'verifying', 'ready')`,
			inst.ID, sshHostKey, sshFingerprint); err != nil && ctx.Err() == nil {
			log.Printf("devbox: recording ssh host key of %s: %v", inst.HostName, err)
		}
	}
	return prov.Create(ctx, req)
}

// resumeInterrupted claims every box whose Create was interrupted (its lease ran out or was
// handed over) and goes on with it in the background. It never orders twice: a box whose process
// died while placing the order, before anything recorded its id, fails and says so.
func (r *Reconciler) resumeInterrupted(ctx context.Context) error {
	names := make([]string, 0, len(r.Providers))
	for name := range r.Providers {
		names = append(names, name)
	}
	rows, err := r.DB.Query(ctx, `SELECT id::text FROM devbox_instances
		WHERE state IN ('provisioning', 'bootstrapping') AND create_lease_until <= now() AND provider = ANY($1)
		ORDER BY created_at`, names)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := r.resumeOne(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("resume devbox %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) resumeOne(ctx context.Context, id string) error {
	hostKey, keyHash, err := newHostKey()
	if err != nil {
		return err
	}
	var inst Instance
	var job createJob
	var step string
	claimed, unlocked := false, false
	err = pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		var spec []byte
		err := tx.QueryRow(ctx, `SELECT id::text, account_id, host_name, provider, provider_instance_id, provider_ip, hourly_usd,
			monthly_usd, state, created_at, hard_expires_at, spend_cap_usd, step, provider_order_id, spec_json
			FROM devbox_instances
			WHERE id = $1 AND state IN ('provisioning', 'bootstrapping') AND create_lease_until <= now()
			FOR UPDATE SKIP LOCKED`, id).
			Scan(&inst.ID, &inst.AccountID, &inst.HostName, &inst.Provider, &inst.ProviderInstanceID, &inst.ProviderIP, &inst.HourlyUSD,
				&inst.MonthlyUSD, &inst.State, &inst.CreatedAt, &inst.HardExpiresAt, &inst.SpendCapUSD, &step, &job.resume.OrderID, &spec)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // another process has it
		}
		if err != nil {
			return err
		}
		if step == StepConnect {
			// Unlocked and booting: Create had nothing left to do but say so.
			unlocked = true
			_, err := tx.Exec(ctx, `UPDATE devbox_instances SET create_lease_until = NULL WHERE id = $1`, id)
			return err
		}
		if len(spec) > 0 {
			if err := json.Unmarshal(spec, &job.spec); err != nil {
				return fmt.Errorf("its spec: %w", err)
			}
		}
		if err := tx.QueryRow(ctx, `UPDATE devbox_instances SET create_token = gen_random_uuid(),
			create_lease_until = now() + $2::interval, create_resumes = create_resumes + 1
			WHERE id = $1 RETURNING create_token::text`, id, createLease).Scan(&job.token); err != nil {
			return err
		}
		// Only the hash of the first key was kept, so the reinstalled box gets a new one.
		if _, err := tx.Exec(ctx, `UPDATE host_keys SET key_hash = $3 WHERE host = $1 AND account_id = $2`,
			inst.HostName, inst.AccountID, keyHash); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err != nil || unlocked || !claimed {
		return err
	}
	job.spec.Provider = inst.Provider
	job.prov, job.hostKey, job.spendCap, job.hardUntil = r.Providers[inst.Provider], hostKey, inst.SpendCapUSD, inst.HardExpiresAt
	job.resume.ProviderInstanceID, job.resume.IP = inst.ProviderInstanceID, inst.ProviderIP
	if job.resume == (Resume{}) && step != "" {
		return r.failProvision(ctx, inst, job.token, errors.New("the server restarted while the order was being placed, and nothing "+
			"recorded whether the provider took it: check the provider's orders before trying again"))
	}
	log.Printf("devbox: resuming the provisioning of %s (%s), interrupted at step %q", inst.HostName, inst.ID, step)
	r.background(r.jobBase(ctx), inst, job, nil)
	return nil
}

// fleetClaudeModels are the Claude models the account's permanent hosts offered in the last day,
// for a new box's Paseo to offer too (Enrollment). A host's list can hold models added by hand to
// its Paseo config, which the image's Claude CLI does not list but runs all the same: a Claude
// model id passes straight through it. Without them the box would refuse the fleet's work.
func (r *Reconciler) fleetClaudeModels(ctx context.Context, accountID int64) ([]hostclient.Model, error) {
	rows, err := r.DB.Query(ctx, `SELECT p.id, p.label, p.description, p.thinking, p.default_thinking
		FROM provider_models p JOIN hosts h ON h.name = p.host JOIN host_keys k ON k.host = h.name
		WHERE k.account_id = $1 AND NOT h.ephemeral AND h.archived_at IS NULL AND h.last_seen > $2 AND p.provider = 'claude'
		ORDER BY h.name, p.position`, accountID, r.now().Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hostclient.Model, error) {
		var m hostclient.Model
		return m, row.Scan(&m.ID, &m.Label, &m.Description, &m.Thinking, &m.DefaultThinking)
	})
	if err != nil {
		return nil, err
	}
	out := make([]hostclient.Model, 0, len(all))
	at := map[string]int{}
	for _, m := range all {
		i, seen := at[m.ID]
		if !seen {
			at[m.ID] = len(out)
			out = append(out, m)
			continue
		}
		have := out[i]
		for _, th := range m.Thinking { // hosts that differ: the box offers every level one of them does
			if !slices.Contains(have.Thinking, th) {
				have.Thinking = append(have.Thinking, th)
			}
		}
		out[i] = have
	}
	return out, nil
}
