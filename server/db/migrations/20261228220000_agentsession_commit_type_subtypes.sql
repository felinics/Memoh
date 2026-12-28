-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_session_commits
    ADD CONSTRAINT chk_agent_session_commits_commit_type CHECK (commit_type IN (
        'IndexEvent.Steer',
        'IndexEvent.Steer.UserMessage',
        'IndexEvent.Steer.AskUserAnswered',
        'IndexEvent.Steer.Schedule',
        'IndexEvent.Steer.ImEvent',
        'IndexEvent.Steer.SubagentCompleted',
        'IndexEvent.Steer.SubagentAsk',
        'IndexEvent.Steer.TurnAborted',
        'IndexEvent.NoSteer',
        'IndexEvent.NoSteer.ProgressNote',
        'IndexEvent.NoSteer.SubagentCreated',
        'IndexEvent.NoSteer.CompactionRejected',
        'IndexEvent.NoSteer.FailureNotice',
        'AssistantMessage.Commentary',
        'AssistantMessage.Final',
        'CompactionPoint',
        'Continuation',
        'Completed.Success',
        'Completed.Failure',
        'Resume',
        'Work.CompletedTool',
        'Work.Event',
        'Work.Event.ExecutionUpdated',
        'Work.Event.DynamicEventObserved',
        'Work.Event.AwaitTimedOut',
        'Work.Reasoning',
        'Work.Unknown',
        'Snapshot.LlmSettings',
        'Snapshot.PendingTools',
        'Snapshot.AskUser',
        'Log.ProviderRequest',
        'Log.Other'
    )) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- squawk-ignore ban-drop-constraint
ALTER TABLE public.agent_session_commits DROP CONSTRAINT IF EXISTS chk_agent_session_commits_commit_type;
