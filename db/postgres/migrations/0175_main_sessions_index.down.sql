-- 0175_main_sessions_index
-- Drop the main-session uniqueness index without blocking bot_sessions writes.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_bot_sessions_main;
