-- 0174_parallel_projects
-- A private project records the developer's plan. Each task belongs to one
-- ordinary chat. Execution, decisions and history stay in the session runtime.
CREATE TABLE IF NOT EXISTS public.parallel_projects (
    team_id      UUID NOT NULL DEFAULT public.memoh_current_team_id()
                 REFERENCES public.teams(id) ON DELETE RESTRICT,
    id           UUID NOT NULL DEFAULT gen_random_uuid(),
    owner_id     UUID NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    request_id   UUID NOT NULL,
    plan_hash    BYTEA NOT NULL,
    title        TEXT NOT NULL,
    goal         TEXT NOT NULL,
    archived     BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, id),
    UNIQUE (team_id, owner_id, request_id)
);

CREATE INDEX IF NOT EXISTS parallel_projects_recent
    ON public.parallel_projects (team_id, owner_id, archived, created_at DESC, id DESC);

-- Keep the user's assignment when its bot or session is removed. Never bind
-- that slot to a different computer, including a bot reusing the same name.
CREATE TABLE IF NOT EXISTS public.parallel_project_tasks (
    team_id      UUID NOT NULL DEFAULT public.memoh_current_team_id()
                 REFERENCES public.teams(id) ON DELETE RESTRICT,
    project_id   UUID NOT NULL,
    position     INTEGER NOT NULL CHECK (position BETWEEN 0 AND 5),
    session_id   UUID,
    title        TEXT NOT NULL,
    instruction  TEXT NOT NULL,
    filename     TEXT NOT NULL,
    PRIMARY KEY (team_id, project_id, position),
    UNIQUE (team_id, session_id),
    UNIQUE (team_id, project_id, filename),
    FOREIGN KEY (team_id, project_id) REFERENCES public.parallel_projects(team_id, id) ON DELETE CASCADE,
    FOREIGN KEY (team_id, session_id) REFERENCES public.bot_sessions(team_id, id) ON DELETE SET NULL (session_id)
);

ALTER TABLE public.parallel_projects ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.parallel_projects FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS parallel_projects_team_select ON public.parallel_projects;
DROP POLICY IF EXISTS parallel_projects_team_insert ON public.parallel_projects;
DROP POLICY IF EXISTS parallel_projects_team_update ON public.parallel_projects;
DROP POLICY IF EXISTS parallel_projects_team_delete ON public.parallel_projects;
CREATE POLICY parallel_projects_team_select ON public.parallel_projects
    FOR SELECT USING (team_id = public.memoh_current_team_id());
CREATE POLICY parallel_projects_team_insert ON public.parallel_projects
    FOR INSERT WITH CHECK (team_id = public.memoh_current_team_id());
CREATE POLICY parallel_projects_team_update ON public.parallel_projects
    FOR UPDATE USING (team_id = public.memoh_current_team_id()) WITH CHECK (team_id = public.memoh_current_team_id());
CREATE POLICY parallel_projects_team_delete ON public.parallel_projects
    FOR DELETE USING (team_id = public.memoh_current_team_id());

ALTER TABLE public.parallel_project_tasks ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.parallel_project_tasks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS parallel_project_tasks_team_select ON public.parallel_project_tasks;
DROP POLICY IF EXISTS parallel_project_tasks_team_insert ON public.parallel_project_tasks;
DROP POLICY IF EXISTS parallel_project_tasks_team_update ON public.parallel_project_tasks;
DROP POLICY IF EXISTS parallel_project_tasks_team_delete ON public.parallel_project_tasks;
CREATE POLICY parallel_project_tasks_team_select ON public.parallel_project_tasks
    FOR SELECT USING (team_id = public.memoh_current_team_id());
CREATE POLICY parallel_project_tasks_team_insert ON public.parallel_project_tasks
    FOR INSERT WITH CHECK (team_id = public.memoh_current_team_id());
CREATE POLICY parallel_project_tasks_team_update ON public.parallel_project_tasks
    FOR UPDATE USING (team_id = public.memoh_current_team_id()) WITH CHECK (team_id = public.memoh_current_team_id());
CREATE POLICY parallel_project_tasks_team_delete ON public.parallel_project_tasks
    FOR DELETE USING (team_id = public.memoh_current_team_id());
