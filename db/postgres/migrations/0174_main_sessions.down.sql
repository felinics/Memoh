-- 0174_main_sessions
-- Discard the main-session designation column without deleting conversations.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE public.bot_sessions DROP COLUMN IF EXISTS is_main;
COMMIT;
