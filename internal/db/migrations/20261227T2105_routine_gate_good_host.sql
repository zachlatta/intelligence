-- The host where a routine's gate has passed and belongs (bot_routines.gate_good_host). A gate is light, so it stays there
-- though that host is short of room, rather than go for room to one where it may not find its tools.
--
-- It starts empty, not with where each gate last answered: a quiet verdict may have followed a failed read. The next clean pass fills it.
-- It only adds. A server from before it reads neither column, and sends gates where it did.

ALTER TABLE bot_routines ADD COLUMN gate_good_host text NOT NULL DEFAULT '';
COMMENT ON COLUMN bot_routines.gate_good_host IS 'The host where its gate belongs: it goes there while that is up and may run bots, however full it is. A scheduled gate''s good verdict (exit 0, nothing on stderr) sets it if bot_routine_firings.gate_settles_over allowed that when the gate was sent. Empty before that, and for a routine with a host of its own, which always goes there';

ALTER TABLE bot_routine_firings ADD COLUMN gate_settles_over text;
COMMENT ON COLUMN bot_routine_firings.gate_settles_over IS 'Settled when its gate was sent: the bot_routines.gate_good_host that a good verdict of it replaces with its own host, empty when there was none yet. It may when there was none, when the bot''s host was set by hand, or when the good one was archived or might no longer run bots. NULL when a pass changes nothing, as on a stand-in while the good host was only down, or once the routine''s own host or gate command was changed before the answer';
