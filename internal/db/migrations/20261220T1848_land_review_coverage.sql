-- A V2 run lands only a commit its gates' reviews and its sign-offs still cover (land service).
-- gate_attestations.rebase_of lists, for a checked commit, the run's reviewed or signed-off commits
-- git proved it an ordinary rebase of when its checks ran (runner.RebaseOf: the reviewed commit,
-- replayed on the checked one's base, merges cleanly to exactly its whole tree); signoff_reviews.sha
-- is the run's HEAD a sign-off decided on. A land is refused unless every gate before it and every
-- sign-off decided on that commit or one it is an ordinary rebase of.
ALTER TABLE gate_attestations ADD COLUMN rebase_of text[]
    CHECK (rebase_of IS NULL OR array_to_string(rebase_of, ',') ~ '^[0-9a-f]{40}([0-9a-f]{24})?(,[0-9a-f]{40}([0-9a-f]{24})?)*$');
ALTER TABLE signoff_reviews ADD COLUMN sha text CHECK (sha IS NULL OR sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$');

COMMENT ON COLUMN gate_attestations.rebase_of IS 'for a check: the run''s commits its gates reviewed or its sign-offs decided on that git proved the checked commit an ordinary rebase of (the reviewed commit replayed on its base merges cleanly to exactly its tree, on the same base or one that moved on); null when none, or when the runner was not asked or could not show it';
COMMENT ON COLUMN signoff_reviews.sha IS 'the run''s HEAD this sign-off decided on: the commit the risk policy read, else HEAD as the run entered the step; null for a decision recorded before it was kept, or when the host did not report HEAD';
