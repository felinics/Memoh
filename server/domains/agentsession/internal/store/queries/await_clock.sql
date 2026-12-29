-- name: GetAwaitClock :one
SELECT clock_timestamp()::timestamptz;
