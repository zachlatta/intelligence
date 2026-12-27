-- Which hosts may run bots' turns (hosts.bot_turns_allowed), and which bots stay where they are, unless
-- that host is down, however full it gets (bots.keep_host). A bot's turn carries its private files and chats, so having room does
-- not make a host one for bots: someone allows it.
--
-- It only adds. A server from before it reads neither, and picks hosts by name as it did.

ALTER TABLE hosts ADD COLUMN bot_turns_allowed boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN hosts.bot_turns_allowed IS 'Bots'' turns and gates may run on it (POST /api/hosts/{host}/bot-turns). Without it none goes there, though it is the only host with room or the only one up: they wait. False for a new host';

ALTER TABLE bots ADD COLUMN keep_host boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN bots.keep_host IS 'Its turns are not moved for room: they go to the host of its last turn or, when that is down or not allowed, the first allowed one by name, as before hosts were chosen by room. True for every bot from before that';

-- Allowed from the start is where bots already are, each host within its own account: one that a live bot or a
-- routine names, and of the account's hosts the one that ran the most of its turns. A host that is only enrolled, or that ran a
-- few turns while the usual one was away, is not: it waits for someone to allow it.
WITH ran AS (
    SELECT DISTINCT ON (account_id) account_id, host
    FROM (SELECT t.account_id, t.host, count(*) AS turns FROM bot_turns t JOIN host_keys k ON k.host = t.host AND k.account_id = t.account_id
          GROUP BY t.account_id, t.host) t
    ORDER BY account_id, turns DESC, host
)
UPDATE hosts h SET bot_turns_allowed = true
FROM host_keys k
WHERE k.host = h.name
  AND (EXISTS (SELECT 1 FROM ran WHERE ran.account_id = k.account_id AND ran.host = h.name)
    OR EXISTS (SELECT 1 FROM bots b WHERE b.account_id = k.account_id AND b.host = h.name AND b.deleted_at IS NULL)
    OR EXISTS (SELECT 1 FROM bot_routines r JOIN bots b ON b.id = r.bot_id
               WHERE b.account_id = k.account_id AND r.host = h.name AND r.status <> 'ended' AND b.deleted_at IS NULL));

-- A bot may keep files in its folder that are no bot files (data, programs), which stay on the host. So no bot
-- from before this moves for room until someone says that it may. Unless its host is down: then it goes to another
-- allowed one, as it did before.
UPDATE bots SET keep_host = true;
