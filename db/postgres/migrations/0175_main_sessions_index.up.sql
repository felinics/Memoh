-- 0175_main_sessions_index
-- Enforce at most one active main session per (team, bot, user). This migration
-- must remain a single statement: golang-migrate then executes CREATE UNIQUE
-- INDEX CONCURRENTLY outside an implicit transaction without blocking reads or
-- writes on public.bot_sessions.
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_bot_sessions_main
    ON public.bot_sessions (team_id, bot_id, created_by_user_id)
    WHERE is_main AND deleted_at IS NULL;
