-- A message sent with a bot's token is from that bot, by the name it has now: its agent's title is
-- what the agent last worked on. The title still names an agent that has no bot. The view is
-- otherwise as 20261222T2210 made it.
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
               (SELECT s.name FROM bot_turns t JOIN bots s ON s.id = t.bot_id
                WHERE t.id = substring(m.author FROM '^(?:bot:[^:]*:)?turn:([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$')::uuid),
               (SELECT s.name FROM bots s
                WHERE s.account_id = m.account_id AND s.slug = substring(m.author FROM '^bot:([^:]+)')
                ORDER BY s.deleted_at DESC NULLS FIRST LIMIT 1),
               (SELECT coalesce(s.name, nullif(btrim(a.title), ''))
                FROM agent_approval_tokens k
                LEFT JOIN agents a ON a.host = k.requested_host AND a.id = k.requested_agent_id
                LEFT JOIN bots s ON s.id = k.bot_id
                WHERE k.id = substring(m.author FROM '^agent-token:([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$')::uuid),
               CASE m.origin_class WHEN 'external_untrusted' THEN 'An agent' WHEN 'bot' THEN 'Another bot' WHEN 'routine' THEN 'A routine' ELSE 'System' END)
       END AS sender
FROM bot_messages m;

COMMENT ON VIEW bot_message_senders IS 'Who wrote each of bot_messages: from_owner is true for the owner''s own words alone, and sender names anyone else (a bot by its name now, also when it used an agent token of its own; an agent without a bot by its title), empty for the owner';
