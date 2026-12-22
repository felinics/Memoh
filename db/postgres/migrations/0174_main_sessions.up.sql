-- 0174_main_sessions
-- Only a first send from the bot's main composer claims a session. Older
-- conversations remain history, even when they are the most recent ones.
-- Bound lock_timeout so a long reader on bot_sessions fails fast instead of
-- queuing subsequent reads and writes behind ACCESS EXCLUSIVE.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE public.bot_sessions
    ADD COLUMN IF NOT EXISTS is_main BOOLEAN NOT NULL DEFAULT false;
COMMIT;
