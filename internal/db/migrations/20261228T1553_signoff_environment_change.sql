-- What a sign-off shows of a change to .intelligence/environment.yaml (README, Repository environments, A
-- commit that changes the file). Additions with defaults: the server before this change runs on them, and
-- what it records, and recorded before, says that nothing of the file was shown.

ALTER TABLE signoff_reviews
    ADD COLUMN environment_state text NOT NULL DEFAULT 'unavailable' CHECK (environment_state IN ('changed', 'unchanged', 'unread', 'unreadable', 'unavailable')),
    ADD COLUMN environment_reason text NOT NULL DEFAULT '',
    ADD COLUMN environment_fix boolean NOT NULL DEFAULT false,
    ADD COLUMN environment_readings integer NOT NULL DEFAULT 0 CHECK (environment_readings >= 0),
    ADD COLUMN environment_change text NOT NULL DEFAULT '',
    ADD COLUMN environment_full boolean NOT NULL DEFAULT false,
    ADD COLUMN environment_from text NOT NULL DEFAULT '',
    ADD COLUMN environment_fingerprint text NOT NULL DEFAULT '',
    ADD COLUMN environment_scripts text[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN signoff_reviews.environment_state IS
    'what the commits of the reviewed change do to .intelligence/environment.yaml: changed, unchanged, unread (not read yet: a person''s approval waits for it), unreadable (it could not be read, three more times either: a person can approve, and no change of the file lands on that) or unavailable (this sign-off shows nothing of it: nobody signs it, or it was recorded, or its container started, before the file was read)';
COMMENT ON COLUMN signoff_reviews.environment_reason IS 'why it is unread, unreadable or unavailable';
COMMENT ON COLUMN signoff_reviews.environment_fix IS 'unread for what the commits hold (a credential, no regular file, another commit than the one signed off): it is not read again, and the run goes back to fix it';
COMMENT ON COLUMN signoff_reviews.environment_readings IS 'how many more checkpoints were taken to read it, after the first did not';
COMMENT ON COLUMN signoff_reviews.environment_change IS 'a changed file as a unified diff, once read never replaced; what looks like a credential is taken out of removed lines';
COMMENT ON COLUMN signoff_reviews.environment_full IS 'the diff has all of the change; a change shown in part does not land';
COMMENT ON COLUMN signoff_reviews.environment_from IS 'the version of the file before the change: its SHA-256, or - for no file';
COMMENT ON COLUMN signoff_reviews.environment_fingerprint IS 'the version of the file the sign-off showed: its SHA-256, or - for no file. A land that changes the file lands only this one, in the place of environment_from';
COMMENT ON COLUMN signoff_reviews.environment_scripts IS 'the files its setup runs that the change touches too';
