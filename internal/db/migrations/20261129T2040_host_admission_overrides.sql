-- Optional per-host workflow queue admission overrides (internal/workflow/queue.go).
-- Any NULL column inherits the server's global limit (DefaultLimits / WORKFLOW_QUEUE_*).
-- A non-NULL 0 turns that limit off for the host.

CREATE TABLE host_admission_overrides (
    host                  text PRIMARY KEY,
    max_concurrent_runs   integer CHECK (max_concurrent_runs IS NULL OR max_concurrent_runs >= 0),
    cpu_pct               double precision CHECK (cpu_pct IS NULL OR (cpu_pct >= 0 AND cpu_pct <= 100)),
    mem_pct               double precision CHECK (mem_pct IS NULL OR (mem_pct >= 0 AND mem_pct <= 100)),
    mem_peak_pct          double precision CHECK (mem_peak_pct IS NULL OR (mem_peak_pct >= 0 AND mem_peak_pct <= 100)),
    load_per_cpu          double precision CHECK (load_per_cpu IS NULL OR load_per_cpu >= 0),
    reserved_memory_bytes bigint CHECK (reserved_memory_bytes IS NULL OR reserved_memory_bytes >= 0),
    reserved_cpus         double precision CHECK (reserved_cpus IS NULL OR reserved_cpus >= 0),
    note                  text NOT NULL DEFAULT '',
    updated_at            timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE host_admission_overrides ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_hosts ON host_admission_overrides FOR SELECT
    USING (host IN (SELECT k.host FROM host_keys k WHERE k.account_id = current_account_id()));

COMMENT ON TABLE host_admission_overrides IS 'Optional per-host workflow queue admission overrides; NULL columns inherit global defaults';
COMMENT ON COLUMN host_admission_overrides.max_concurrent_runs IS 'Maximum active workflow runs admitted on this host (0 = unlimited, NULL = inherit)';
COMMENT ON COLUMN host_admission_overrides.cpu_pct IS 'Projected CPU busy % ceiling for admission (0 = off, NULL = inherit global default)';
COMMENT ON COLUMN host_admission_overrides.mem_pct IS 'Projected steady memory % ceiling for admission (0 = off, NULL = inherit global default)';
COMMENT ON COLUMN host_admission_overrides.mem_peak_pct IS 'Projected peak memory % ceiling for admission (0 = off, NULL = inherit global default)';
COMMENT ON COLUMN host_admission_overrides.load_per_cpu IS 'Projected 1-minute load per CPU ceiling for admission (0 = off, NULL = inherit global default)';
COMMENT ON COLUMN host_admission_overrides.reserved_memory_bytes IS 'Minimum free memory floor in bytes kept unallocated for non-workflow workloads (0 = off, NULL = inherit)';
COMMENT ON COLUMN host_admission_overrides.reserved_cpus IS 'Minimum free CPUs kept unallocated for non-workflow workloads (0 = off, NULL = inherit)';
COMMENT ON COLUMN host_admission_overrides.note IS 'Short operator note explaining why this host has admission overrides';

-- Seed porygon (when enrolled) with conservative overflow defaults that keep at least ~4 GiB RAM
-- and 2 CPUs free for computer use. Other hosts remain unchanged.
INSERT INTO host_admission_overrides (
    host, max_concurrent_runs, cpu_pct, mem_pct, mem_peak_pct, load_per_cpu,
    reserved_memory_bytes, reserved_cpus, note
)
SELECT 'porygon', 2, 70, 75, 90, 1.0, 4294967296, 2, 'Reserve headroom for computer use'
WHERE EXISTS (SELECT 1 FROM hosts WHERE name = 'porygon')
   OR EXISTS (SELECT 1 FROM host_keys WHERE host = 'porygon')
ON CONFLICT (host) DO NOTHING;
