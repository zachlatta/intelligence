-- Optional per-host free-disk floor override in host_admission_overrides
-- (NULL inherits WORKFLOW_QUEUE_MIN_DISK_FREE / DefaultLimits().MinDiskFreeBytes; 0 turns it off).
ALTER TABLE host_admission_overrides
    ADD COLUMN min_disk_free_bytes bigint CHECK (min_disk_free_bytes IS NULL OR min_disk_free_bytes >= 0);

COMMENT ON COLUMN host_admission_overrides.min_disk_free_bytes IS 'Minimum free disk floor in bytes required for admission (0 = off, NULL = inherit global default)';
