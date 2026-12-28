-- New messages already have records, including those written while this
-- migration waited. Only the historical cohort can be labelled unknown.
INSERT INTO bot_requests (asked_message_id, account_id, bot_id, carrier_bot_id, asked_at, historical)
SELECT id, account_id, bot_id, bot_id, created_at, true FROM bot_messages m
WHERE role = 'user' AND origin_class = 'owner' AND copy_of_message_id IS NULL
  AND created_at >= now() - interval '7 days'
  AND NOT EXISTS (SELECT 1 FROM bot_request_goal_openings o
      WHERE o.message_id=m.id AND o.asked_message_id IS NOT NULL AND o.asked_message_id<>m.id)
ON CONFLICT DO NOTHING;

UPDATE bot_requests r SET state = f.decision, ended_at = f.ended_at, ended_by_kind = f.ended_by_kind,
    ended_by_id = f.ended_by_id, carrier_bot_id = f.carrier_bot_id
FROM public.bot_request_facts_for(ARRAY(SELECT asked_message_id FROM bot_requests WHERE historical AND state='open')) f
WHERE f.asked_message_id = r.asked_message_id AND r.historical AND r.state='open';
