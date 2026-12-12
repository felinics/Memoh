-- name: InsertLegalAcceptance :one
INSERT INTO public.iam_legal_acceptances (
    id,
    user_id,
    document_type,
    document_version,
    document_url,
    accepted_at,
    ip_masked,
    user_agent_summary,
    signup_method
)
VALUES (
    sqlc.arg(id),
    sqlc.arg(user_id),
    sqlc.arg(document_type),
    sqlc.arg(document_version),
    sqlc.arg(document_url),
    sqlc.arg(accepted_at),
    sqlc.arg(ip_masked),
    sqlc.arg(user_agent_summary),
    sqlc.arg(signup_method)
)
RETURNING id, user_id, document_type, document_version, document_url, accepted_at, ip_masked, user_agent_summary, signup_method;

-- name: ListUserLegalAcceptances :many
SELECT id, user_id, document_type, document_version, document_url, accepted_at, ip_masked, user_agent_summary, signup_method
FROM public.iam_legal_acceptances
WHERE user_id = sqlc.arg(user_id)
ORDER BY accepted_at DESC, id DESC
LIMIT sqlc.arg(page_limit);
