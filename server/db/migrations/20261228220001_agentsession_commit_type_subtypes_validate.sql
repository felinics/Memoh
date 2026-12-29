-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_session_commits
    VALIDATE CONSTRAINT chk_agent_session_commits_commit_type;

-- Superseded by validated superset constraint chk_agent_session_commits_commit_type.
-- squawk-ignore ban-drop-constraint
ALTER TABLE public.agent_session_commits DROP CONSTRAINT IF EXISTS agent_session_commits_commit_type_check;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_session_commits
    ADD CONSTRAINT agent_session_commits_commit_type_check CHECK (commit_type IN (
        'IndexEvent.Steer', 'IndexEvent.NoSteer',
        'AssistantMessage.Commentary', 'AssistantMessage.Final',
        'CompactionPoint', 'Continuation',
        'Completed.Success', 'Completed.Failure', 'Resume',
        'Work.CompletedTool', 'Work.Event', 'Work.Reasoning', 'Work.Unknown',
        'Snapshot.LlmSettings', 'Snapshot.PendingTools', 'Snapshot.AskUser',
        'Log.ProviderRequest', 'Log.Other'
    )) NOT VALID;
