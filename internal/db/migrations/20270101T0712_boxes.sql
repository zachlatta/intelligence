-- deploy: overlap (nullable host and session fields, no existing bookings change owner)
-- schema-growth: tables +5, views +1, columns +71, functions +2, triggers +2 (durable workspaces, placement, execution and terminals outlive individual shell credentials)
ALTER TABLE hosts ADD COLUMN box_ready_at timestamptz;
CREATE TABLE boxes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    request_id uuid NOT NULL,
    owner_kind text NOT NULL CHECK (owner_kind IN ('personal','workflow')),
    run_id uuid UNIQUE REFERENCES workflow_runs ON DELETE CASCADE,
    repo text NOT NULL DEFAULT '',
    branch text NOT NULL DEFAULT '',
    image text NOT NULL,
    policy_version integer NOT NULL DEFAULT 1,
    desired_state text NOT NULL DEFAULT 'running' CHECK (desired_state IN ('running','stopped','deleted')),
    phase text NOT NULL DEFAULT 'queued' CHECK (phase IN ('queued','starting','running','stopping','stopped','failed','lost','removing','deleted')),
    generation bigint NOT NULL DEFAULT 1 CHECK (generation > 0),
    last_activity_at timestamptz NOT NULL DEFAULT now(),
    idle_warned_at timestamptz,
    stopped_at timestamptz,
    reminder_sent_at timestamptz,
    storage_path text NOT NULL DEFAULT '',
    snapshot_meta jsonb NOT NULL DEFAULT '{}',
    recovery_status text NOT NULL DEFAULT '',
    created_by_host text NOT NULL,
    deleted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (account_id,request_id),
    UNIQUE (account_id,id),
    CHECK ((owner_kind='workflow') = (run_id IS NOT NULL)),
    CHECK ((phase='deleted') = (deleted_at IS NOT NULL))
);

CREATE FUNCTION box_owner_check() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='UPDATE' AND (OLD.id,OLD.account_id,OLD.owner_kind,OLD.run_id) IS DISTINCT FROM
       (NEW.id,NEW.account_id,NEW.owner_kind,NEW.run_id) THEN
        RAISE EXCEPTION 'box owner is immutable';
    END IF;
    IF NEW.run_id IS NOT NULL AND NOT EXISTS (SELECT FROM workflow_runs
        WHERE id=NEW.run_id AND account_id=NEW.account_id AND runtime='container') THEN
        RAISE EXCEPTION 'wrong box owner';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER box_owner BEFORE INSERT OR UPDATE OF id,account_id,owner_kind,run_id ON boxes
    FOR EACH ROW EXECUTE FUNCTION box_owner_check();

CREATE TABLE box_placements (
    box_id uuid PRIMARY KEY,
    account_id bigint NOT NULL,
    pool text NOT NULL DEFAULT 'default',
    host text,
    req_cpus double precision NOT NULL DEFAULT 2 CHECK (req_cpus>0),
    req_mem bigint NOT NULL DEFAULT 4294967296 CHECK (req_mem>0),
    req_disk bigint NOT NULL DEFAULT 10737418240 CHECK (req_disk>=0),
    services_mem bigint NOT NULL DEFAULT 0 CHECK (services_mem>=0),
    labels jsonb NOT NULL DEFAULT '{}',
    gpus integer NOT NULL DEFAULT 0 CHECK (gpus>=0),
    gpu_uuids text[] NOT NULL DEFAULT '{}',
    queue_reason text NOT NULL DEFAULT '',
    placed_at timestamptz,
    lost_at timestamptz,
    FOREIGN KEY (account_id,box_id) REFERENCES boxes(account_id,id) ON DELETE CASCADE
);
CREATE INDEX box_host ON box_placements(host);

CREATE TABLE box_containers (
    box_id uuid PRIMARY KEY,
    account_id bigint NOT NULL,
    host text NOT NULL,
    container_id text NOT NULL,
    generation bigint NOT NULL,
    phase text NOT NULL,
    head_sha text NOT NULL DEFAULT '',
    restored_sha text NOT NULL DEFAULT '',
    telemetry jsonb NOT NULL DEFAULT '{}',
    paseo_health text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (account_id,box_id) REFERENCES boxes(account_id,id) ON DELETE CASCADE
);

CREATE TABLE box_terminals (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    box_id uuid NOT NULL,
    account_id bigint NOT NULL,
    generation bigint NOT NULL,
    caller_host text NOT NULL,
    state text NOT NULL CHECK (state IN ('attached','detached','exited')),
    exit_code integer,
    last_activity_at timestamptz NOT NULL DEFAULT now(),
    attached_at timestamptz NOT NULL DEFAULT now(),
    detached_at timestamptz,
    FOREIGN KEY (account_id,box_id) REFERENCES boxes(account_id,id) ON DELETE CASCADE
);
CREATE INDEX box_terminal_generation ON box_terminals(box_id,generation);

CREATE TABLE box_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    box_id uuid,
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    generation bigint,
    caller_host text NOT NULL,
    target_host text NOT NULL DEFAULT '',
    action text NOT NULL,
    result text NOT NULL,
    at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (account_id,box_id) REFERENCES boxes(account_id,id) ON DELETE CASCADE
);
CREATE INDEX box_history ON box_events(box_id,at);
ALTER TABLE boxes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON boxes FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE box_placements ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON box_placements FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE box_containers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON box_containers FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE box_terminals ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON box_terminals FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE box_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON box_events FOR SELECT USING (account_id = (SELECT current_account_id()));

ALTER TABLE shell_sessions ADD COLUMN box_id uuid, ADD COLUMN generation bigint,
    ADD FOREIGN KEY (account_id,box_id) REFERENCES boxes(account_id,id) ON DELETE CASCADE,
    ADD CHECK ((box_id IS NULL) = (generation IS NULL));
CREATE UNIQUE INDEX box_epoch ON shell_sessions(box_id,generation) WHERE box_id IS NOT NULL;
CREATE UNIQUE INDEX box_live_epoch ON shell_sessions(box_id) WHERE ended_at IS NULL AND box_id IS NOT NULL;
GRANT SELECT (box_id) ON shell_sessions TO intelligence_secret_broker;

CREATE FUNCTION box_epoch_check() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT FROM boxes b WHERE b.id=NEW.box_id AND b.account_id=NEW.account_id
        AND b.owner_kind='personal' AND b.generation=NEW.generation AND b.desired_state='running'
        AND b.repo=NEW.repo_url AND b.image=NEW.image) THEN
        RAISE EXCEPTION 'invalid personal box epoch';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER box_epoch_owner BEFORE INSERT OR UPDATE OF box_id,generation,account_id ON shell_sessions
    FOR EACH ROW WHEN (NEW.box_id IS NOT NULL) EXECUTE FUNCTION box_epoch_check();

-- Existing readers still see workflow counts in host_capacity. Stopped workspaces keep disk only.
CREATE VIEW box_bookings WITH (security_invoker = true) AS
SELECT p.account_id,p.run_id AS id,p.host,p.req_cpus,p.req_mem,p.services_mem,p.req_disk,p.gpu_uuids,
       r.status='starting' AS starting,false AS personal
FROM run_placements p JOIN workflow_runs r ON r.id=p.run_id
WHERE r.status NOT IN ('failed','canceled','succeeded','waiting','parked_signoff','queued','waiting_dependency','dependency_blocked')
AND NOT EXISTS (SELECT FROM boxes b JOIN box_placements x ON x.box_id=b.id WHERE b.run_id=p.run_id)
UNION ALL
SELECT p.account_id,b.id,p.host,
       CASE WHEN b.phase IN ('starting','running','stopping') THEN p.req_cpus ELSE 0 END,
       CASE WHEN b.phase IN ('starting','running','stopping') THEN p.req_mem ELSE 0 END,
       CASE WHEN b.phase IN ('starting','running','stopping') THEN p.services_mem ELSE 0 END,
       p.req_disk,CASE WHEN b.phase IN ('starting','running','stopping') THEN p.gpu_uuids ELSE '{}' END,
       b.phase='starting',b.owner_kind='personal'
FROM box_placements p JOIN boxes b ON b.id=p.box_id WHERE b.deleted_at IS NULL;
