-- Skip standalone provider tool-result image markdown emitted by Paseo's Claude provider
-- as separate assistant_message entries (e.g. `![Image](file:///tmp/paseo-attachments-...)`
-- or `![Image](data:image/...)`), matching Paseo's isProviderImageMarkdown pattern.

CREATE OR REPLACE VIEW grimm_thread WITH (security_invoker = true) AS
SELECT g.session_id, 'm' || g.id AS item_id, g.created_at AS at, g.id AS message_id, NULL::integer AS epoch,
       NULL::integer AS seq, g.kind, g.sender, g.body, g.data, NULL::jsonb AS item, g.delivered_at
FROM grimm_messages g WHERE g.channel = 'thread'
UNION ALL
SELECT m.session_id, 't' || m.epoch || '.' || e.seq_start, coalesce(e.at, m.created_at), NULL, m.epoch, e.seq_start,
       e.kind, 'grimm', e.text, '{}'::jsonb, e.item, NULL
FROM grimm_managers m
JOIN transcript_entries e ON e.host = m.host AND e.agent_id = m.agent_id
LEFT JOIN LATERAL (
    SELECT min(hm.created_at) AS first_human_at
    FROM grimm_messages hm
    WHERE hm.session_id = m.session_id AND hm.kind = 'human'
) h ON m.prestarted
LEFT JOIN LATERAL (
    SELECT u.seq_start AS second_user_seq
    FROM transcript_entries u
    WHERE u.host = m.host AND u.agent_id = m.agent_id AND u.kind = 'user_message'
    ORDER BY u.seq_start ASC OFFSET 1 LIMIT 1
) u2 ON m.prestarted
WHERE m.agent_id <> ''
  AND e.kind IN ('assistant_message', 'tool_call', 'reasoning')
  AND NOT (
    e.kind = 'assistant_message'
    AND e.text ~ '^\s*!\[[^]]*\]\((file://|data:image/)[^)]*\)\s*$'
  )
  AND (
    NOT m.prestarted
    OR (
      h.first_human_at IS NOT NULL
      AND (
        (u2.second_user_seq IS NOT NULL AND e.seq_start >= u2.second_user_seq)
        OR (u2.second_user_seq IS NULL AND coalesce(e.at, m.created_at) >= h.first_human_at)
      )
    )
  );
