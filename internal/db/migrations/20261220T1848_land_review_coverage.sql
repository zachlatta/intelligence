-- A V2 run lands only a commit its gates' reviews and its sign-offs still cover (land service).
-- gate_attestations.change_id is what a checked commit changes since it left the base branch
-- (runner.ChangeID: the same for an ordinary rebase of it, different after an edit), recorded
-- with its checks; signoff_reviews.sha is the run's HEAD a sign-off decided on. A land is refused
-- unless every gate before it and every sign-off reviewed that commit, or one with the same change.
ALTER TABLE gate_attestations ADD COLUMN change_id text CHECK (change_id IS NULL OR change_id ~ '^c1:[0-9a-f]{64}$');
ALTER TABLE signoff_reviews ADD COLUMN sha text CHECK (sha IS NULL OR sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$');

COMMENT ON COLUMN gate_attestations.change_id IS 'for a check: what the checked commit changes since its merge base with the base branch (three lines of context, without line numbers or blob ids), so an ordinary rebase keeps it and an edit, or a line moved past unchanged code, does not; null when the runner could not read it';
COMMENT ON COLUMN signoff_reviews.sha IS 'the run''s HEAD this sign-off decided on: the commit the risk policy read, else HEAD as the run entered the step; null for a decision recorded before it was kept, or when the host did not report HEAD';
