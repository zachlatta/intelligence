-- Who each line of a thread update is about. A "[Grimm update]" row in grimm_messages carries the
-- wakeups it delivered (grimm_wakeups.message_id); each wakeup names its worker, or a linked run
-- through its fold key (run:<id>). The phone's Fleet tab files each update line under that worker
-- or run (one with neither is the manager's own, such as "Grimm was updated") instead of showing
-- update rows in the chat. item_id matches grimm_thread.item_id. Dropped wakeups never went out.
CREATE VIEW grimm_update_subjects WITH (security_invoker = true) AS
SELECT w.session_id,
       w.account_id,
       'm' || w.message_id AS item_id,
       w.message_id,
       w.id AS wakeup_id,
       nullif(w.worker, '') AS worker,
       CASE WHEN w.fold_key LIKE 'run:%' THEN nullif(substr(w.fold_key, 5), '') END AS run_id,
       w.summary,
       coalesce(w.delivered_at, w.created_at) AS at
FROM grimm_wakeups w
WHERE w.message_id IS NOT NULL AND NOT w.dropped;
