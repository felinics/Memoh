-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspace_enrollments
    VALIDATE CONSTRAINT chk_ws_enrollment_protocol,
    VALIDATE CONSTRAINT chk_ws_enrollment_browser,
    VALIDATE CONSTRAINT chk_ws_enrollment_cancellation;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- No-op: the expansion owns and removes the constraints.
