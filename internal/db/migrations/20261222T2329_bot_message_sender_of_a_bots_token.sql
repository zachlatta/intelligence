-- A message sent with a bot's token is from that bot, by the name it has now: its agent's title is
-- what the agent last worked on. The bot is the one the token names, else the one whose turn the
-- agent that asked for the token ran (a token that names no agent matches none: a turn that waits
-- has no agent either). The title still names an agent that has no bot.
--
-- Each lookup takes its id or slug out of the author first, in a subquery that OFFSET 0 keeps apart,
-- and then finds it by index. Compared with a regex straight away, as 20261222T2210 did, an account's
-- role read the whole table for each message: row-level security must come before substring, which is
-- not leakproof. The view is otherwise as that made it.

-- For the turns an agent ran.
CREATE INDEX bot_turns_agent ON bot_turns (host, agent_id, created_at DESC) WHERE agent_id <> '';

CREATE OR REPLACE VIEW bot_message_senders WITH (security_invoker = true) AS
SELECT m.id AS message_id,
       m.account_id,
       m.bot_id,
       m.thread_id,
       m.role = 'user' AND m.origin_class = 'owner' AS from_owner,
       CASE
           WHEN m.role = 'user' AND m.origin_class = 'owner' THEN ''
           WHEN m.role = 'system' THEN 'System'
           WHEN m.role = 'bot' THEN (SELECT o.name FROM bots o WHERE o.id = m.bot_id)
           ELSE coalesce(
               (SELECT s.name
                FROM (SELECT substring(m.author FROM '^(?:bot:[^:]*:)?turn:([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$')::uuid AS id OFFSET 0) x
                JOIN bot_turns t ON t.id = x.id JOIN bots s ON s.id = t.bot_id),
               (SELECT s.name
                FROM (SELECT substring(m.author FROM '^bot:([^:]+)') AS slug OFFSET 0) x
                JOIN bots s ON s.account_id = m.account_id AND s.slug = x.slug
                ORDER BY s.deleted_at DESC NULLS FIRST LIMIT 1),
               (SELECT coalesce(s.name,
                                (SELECT b.name FROM bot_turns t JOIN bots b ON b.id = t.bot_id
                                 WHERE t.host = k.requested_host AND t.agent_id = k.requested_agent_id AND t.agent_id <> ''
                                 ORDER BY t.created_at DESC LIMIT 1),
                                nullif(btrim(a.title), ''))
                FROM (SELECT substring(m.author FROM '^agent-token:([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$')::uuid AS id OFFSET 0) x
                JOIN agent_approval_tokens k ON k.id = x.id
                LEFT JOIN agents a ON a.host = k.requested_host AND a.id = k.requested_agent_id
                LEFT JOIN bots s ON s.id = k.bot_id),
               CASE m.origin_class WHEN 'external_untrusted' THEN 'An agent' WHEN 'bot' THEN 'Another bot' WHEN 'routine' THEN 'A routine' ELSE 'System' END)
       END AS sender
FROM bot_messages m;

COMMENT ON VIEW bot_message_senders IS 'Who wrote each of bot_messages: from_owner is true for the owner''s own words alone, and sender names anyone else (a bot by its name now, also when it used an agent token of its own or its agent did; an agent without a bot by its title), empty for the owner';
