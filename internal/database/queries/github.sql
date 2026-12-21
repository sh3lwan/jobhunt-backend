-- GitHub brag documents: the API side. Tokens and device codes are never
-- selected here; only the jobbridge worker reads them.

-- name: RequestGithubConnection :exec
INSERT INTO github_connections (user_id, status, include_private, requested_at, updated_at)
VALUES ($1, 'requested', $2, now(), now())
ON CONFLICT (user_id) DO UPDATE
SET status = 'requested', include_private = EXCLUDED.include_private,
    user_code = NULL, verification_uri = NULL, code_expires_at = NULL,
    device_code_encrypted = NULL, error = NULL,
    requested_at = now(), updated_at = now();

-- name: GetGithubConnection :one
SELECT user_id, status, include_private, user_code, verification_uri, code_expires_at,
       github_login, scopes, error,
       repos_status, repos_error, repos_listed_at,
       sync_status, sync_error, synced_at,
       requested_at, connected_at
FROM github_connections
WHERE user_id = $1;

-- Removes the stored token and everything pulled with it. Brag documents stay.
-- name: DeleteGithubConnection :execrows
DELETE FROM github_connections WHERE user_id = $1;

-- name: DeleteGithubRepos :exec
DELETE FROM github_repos WHERE user_id = $1;

-- name: RequestGithubRepoListing :execrows
UPDATE github_connections
SET repos_status = 'requested', repos_error = NULL, updated_at = now()
WHERE user_id = $1 AND status = 'connected' AND repos_status NOT IN ('requested', 'running');

-- name: ListGithubRepos :many
SELECT r.id, r.full_name, r.owner, r.owner_type, r.is_private, r.is_fork, r.description,
       r.commit_count, r.last_commit_at, r.selected, r.synced_at,
       (SELECT count(*) FROM github_contributions c WHERE c.repo_id = r.id) AS pulled_count
FROM github_repos r
WHERE r.user_id = $1
ORDER BY r.owner_type DESC, r.owner, r.commit_count DESC NULLS LAST, r.full_name;

-- name: SetGithubRepoSelection :exec
UPDATE github_repos
SET selected = (id = ANY (sqlc.arg(selected_ids)::bigint[]))
WHERE user_id = sqlc.arg(user_id);

-- name: RequestGithubSync :execrows
UPDATE github_connections
SET sync_status = 'requested', sync_error = NULL, updated_at = now()
WHERE user_id = $1 AND status = 'connected' AND sync_status NOT IN ('requested', 'running');

-- One row per organisation (or personal repository) that has selected repositories.
-- name: ListBragScopes :many
SELECT (CASE WHEN r.owner_type = 'Organization' THEN r.owner ELSE r.full_name END)::text AS scope,
       (CASE WHEN r.owner_type = 'Organization' THEN 'org' ELSE 'repo' END)::text AS scope_kind
FROM github_repos r
WHERE r.user_id = $1 AND r.selected
GROUP BY 1, 2
ORDER BY 1;

-- name: RequestBragDocument :exec
INSERT INTO brag_documents (user_id, scope, scope_kind, status, requested_at)
VALUES ($1, $2, $3, 'requested', now())
ON CONFLICT (user_id, scope) DO UPDATE
SET status = 'requested', error = NULL, requested_at = now()
WHERE brag_documents.status NOT IN ('requested', 'running');

-- name: ListBragDocuments :many
SELECT id, scope, scope_kind, cv_company, use_as_project, status, stats, error, requested_at, generated_at,
       (markdown IS NOT NULL)::boolean AS has_markdown
FROM brag_documents
WHERE user_id = $1
ORDER BY scope;

-- name: GetBragDocument :one
SELECT id, scope, scope_kind, cv_company, use_as_project, status, markdown, stats, error, requested_at, generated_at
FROM brag_documents
WHERE id = $1 AND user_id = $2;

-- name: SetBragDocumentCompany :execrows
UPDATE brag_documents
SET cv_company = NULLIF(sqlc.arg(cv_company)::text, '')
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id);

-- Whether a personal repository's document may become a Projects entry on tailored CVs.
-- name: SetBragDocumentUseAsProject :execrows
UPDATE brag_documents
SET use_as_project = sqlc.arg(use_as_project)
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id);

-- name: DeleteBragDocument :execrows
DELETE FROM brag_documents WHERE id = $1 AND user_id = $2;
