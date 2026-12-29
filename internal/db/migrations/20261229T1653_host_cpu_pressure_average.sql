-- The average CPU pressure of each minute, beside the most of its 10-second averages (psi_cpu_some),
-- whose mean over an hour says more than the hour's pressure was. Zero-downtime: a nullable column.
ALTER TABLE host_minutes ADD COLUMN psi_cpu_some_avg real;

COMMENT ON COLUMN host_minutes.psi_cpu_some IS
    'CPU pressure: the most of the minute''s 10-second averages, in % of the time that some tasks waited for a CPU. The run queue decides by it';
COMMENT ON COLUMN host_minutes.psi_cpu_some_avg IS
    'CPU pressure over the whole minute: % of it that some tasks waited for a CPU, from the change of the kernel''s counter (total in /proc/pressure/cpu). NULL when not known (an older host client, macOS, no counter, the client''s first minute, a counter that began again), never 0 for that. The run queue does not read it';
