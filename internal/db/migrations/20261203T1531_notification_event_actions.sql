-- A notification's buttons travel to native clients too: the Android app, connected, suppresses the
-- browser's push on the phone and shows its own notice from notification_events, so a run that failed
-- before any agent started needs its one-tap Retry there as well.
ALTER TABLE notification_events ADD COLUMN actions jsonb NOT NULL DEFAULT '[]'::jsonb;

COMMENT ON COLUMN notification_events.actions IS 'The notice''s buttons, a JSON array of {action, title, url}: url is a same-origin JSON route under /api/ the client POSTs to when tapped (e.g. Retry: /api/workflow-runs/<id>/retry), then opens the Location it returns';
