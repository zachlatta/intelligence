-- Where an account's owner is, as a time zone: what their phone or browser last said of itself when
-- they sent a bot a message (POST /api/bots/{id}/messages timeZone). A bot's turn gives the time there.

CREATE TABLE owner_time_zones (
    account_id  bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    time_zone   text NOT NULL CHECK (time_zone <> ''),
    reported_at timestamptz NOT NULL
);

COMMENT ON TABLE owner_time_zones IS 'The time zone each account''s owner was last in, as their phone or browser reported it with a message to a bot; no row until one has. Bots give the owner times in it (README, Bots: Execution)';
COMMENT ON COLUMN owner_time_zones.account_id IS 'The account whose owner it is';
COMMENT ON COLUMN owner_time_zones.time_zone IS 'IANA time zone name, such as Europe/Berlin';
COMMENT ON COLUMN owner_time_zones.reported_at IS 'When the message that last reported it was sent';

ALTER TABLE owner_time_zones ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON owner_time_zones FOR SELECT
    USING (account_id = (SELECT current_account_id()));
