-- Hypervisor CPU steal time per minute on Linux hosts (internal/resources):
-- cpu_avg_pct and cpu_max_pct remain total non-idle CPU (executing + steal) so admission and
-- capacity never count stolen time as free; cpu_steal_avg_pct and cpu_steal_max_pct separate
-- time lost to the hypervisor (NULL on macOS or older host binaries).
ALTER TABLE host_minutes
    ADD COLUMN cpu_steal_avg_pct real,
    ADD COLUMN cpu_steal_max_pct real;

COMMENT ON COLUMN host_minutes.cpu_steal_avg_pct IS 'average % of CPU time stolen by the hypervisor during the minute (Linux /proc/stat steal; NULL when unknown)';
COMMENT ON COLUMN host_minutes.cpu_steal_max_pct IS 'peak % of CPU time stolen by the hypervisor during the minute (Linux /proc/stat steal; NULL when unknown)';

-- host_current appends cpu_steal_avg_pct, cpu_steal_max_pct and cpu_exec_avg_pct at the end so
-- CREATE OR REPLACE VIEW preserves existing column order for dependent views.
CREATE OR REPLACE VIEW host_current WITH (security_invoker = true) AS
SELECT c.host, c.minute, c.samples, c.cpus, c.cpu_avg_pct, c.cpu_max_pct,
       c.load1, c.load5, c.load15,
       c.mem_total, c.mem_available_min, c.swap_total, c.swap_used_max,
       c.disk_total, c.disk_available_min,
       c.psi_cpu_some, c.psi_mem_some, c.psi_mem_full, c.psi_io_some, c.psi_io_full,
       c.oom_kills, c.paseo_mem_max, c.paseo_mem_peak, c.paseo_oom_kills,
       c.disk_read_bps, c.disk_write_bps, c.disk_iops,
       c.disk_read_bps_max, c.disk_write_bps_max, c.disk_busy_avg_pct, c.disk_busy_max_pct,
       c.mem_used_frac, c.disk_used_frac, c.fresh, c.load1_per_cpu,
       coalesce(s.intermittent, false) AS intermittent,
       coalesce(s.available, false) AS available,
       coalesce(s.availability, 'offline') AS availability,
       c.cpu_steal_avg_pct,
       c.cpu_steal_max_pct,
       CASE WHEN c.cpu_avg_pct IS NOT NULL AND c.cpu_steal_avg_pct IS NOT NULL
            THEN greatest(c.cpu_avg_pct - c.cpu_steal_avg_pct, 0) END AS cpu_exec_avg_pct
FROM (
    SELECT DISTINCT ON (host) h.*,
           CASE WHEN mem_total > 0 THEN 1 - mem_available_min::double precision / mem_total END AS mem_used_frac,
           CASE WHEN disk_total > 0 THEN 1 - disk_available_min::double precision / disk_total END AS disk_used_frac,
           minute > now() - interval '3 minutes' AS fresh,
           CASE WHEN cpus > 0 THEN load1::double precision / cpus END AS load1_per_cpu
    FROM host_minutes h
    ORDER BY host, minute DESC
) c
LEFT JOIN host_status s ON s.name = c.host;

-- host_days appends daily average/peak steal and average executing CPU.
CREATE OR REPLACE VIEW host_days WITH (security_invoker = true) AS
SELECT host, date_trunc('day', minute) AS day,
       avg(cpu_avg_pct) AS cpu_avg_pct, max(cpu_max_pct) AS cpu_max_pct,
       max(1 - mem_available_min::double precision / nullif(mem_total, 0)) AS mem_used_frac_max,
       max(psi_mem_some) AS psi_mem_some_max, max(psi_mem_full) AS psi_mem_full_max,
       sum(oom_kills) AS oom_kills, max(paseo_mem_max) AS paseo_mem_max,
       max(load1) AS load1_max, max(load1::double precision / nullif(cpus, 0)) AS load1_per_cpu_max,
       max(1 - disk_available_min::double precision / nullif(disk_total, 0)) AS disk_used_frac_max,
       avg(disk_busy_avg_pct) AS disk_busy_avg_pct, max(disk_busy_max_pct) AS disk_busy_max_pct,
       sum(disk_read_bps::double precision * 60) AS disk_read_bytes, sum(disk_write_bps::double precision * 60) AS disk_write_bytes,
       avg(cpu_steal_avg_pct) AS cpu_steal_avg_pct, max(cpu_steal_max_pct) AS cpu_steal_max_pct,
       avg(CASE WHEN cpu_avg_pct IS NOT NULL AND cpu_steal_avg_pct IS NOT NULL
                THEN greatest(cpu_avg_pct - cpu_steal_avg_pct, 0) END) AS cpu_exec_avg_pct
FROM host_minutes
GROUP BY host, date_trunc('day', minute);
