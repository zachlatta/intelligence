-- Balloon-aware memory ceiling and per-run admission reason.
-- A KVM guest with dynamic ballooning idles at a lower mem_total than its configured max;
-- hosts.mem_ceiling_bytes optionally pins a host's memory ceiling (0 = auto from host_minutes).
-- workflow_runs.admission_reason records why each run was admitted (normal, balloon ceiling,
-- light run, solo, unmonitored, immediate priority, or started by hand).
ALTER TABLE hosts ADD COLUMN mem_ceiling_bytes bigint NOT NULL DEFAULT 0 CHECK (mem_ceiling_bytes >= 0);
ALTER TABLE workflow_runs ADD COLUMN admission_reason text NOT NULL DEFAULT '';

COMMENT ON COLUMN hosts.mem_ceiling_bytes IS 'optional configured memory ceiling in bytes for balloon-aware admission (0 uses observed max mem_total from host_minutes)';
COMMENT ON COLUMN workflow_runs.admission_reason IS 'why the admission controller admitted this run when it last left or bypassed the queue';
