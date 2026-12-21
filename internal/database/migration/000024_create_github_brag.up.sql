-- GitHub brag documents. The jobbridge worker does all GitHub and model work;
-- the API only reads and writes these rows. Row statuses are the work queue:
-- a row set to 'requested' is picked up by the worker.

-- One GitHub login per user, made with GitHub's device flow.
-- status: requested -> pending (code shown to the user) -> connected | failed
CREATE TABLE IF NOT EXISTS github_connections (
    user_id BIGINT PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    status TEXT NOT NULL DEFAULT 'requested',
    -- false: public repositories only (no scope beyond org membership).
    include_private BOOLEAN NOT NULL DEFAULT false,
    user_code TEXT,
    verification_uri TEXT,
    code_expires_at TIMESTAMPTZ,
    poll_interval_seconds INTEGER,
    -- Both encrypted by the worker (AES-256-GCM); the API never returns them.
    device_code_encrypted TEXT,
    token_encrypted TEXT,
    github_login TEXT,
    scopes TEXT,
    error TEXT,
    -- Listing repositories and pulling contributions: idle | requested | running | done | failed
    repos_status TEXT NOT NULL DEFAULT 'idle',
    repos_error TEXT,
    repos_listed_at TIMESTAMPTZ,
    sync_status TEXT NOT NULL DEFAULT 'idle',
    sync_error TEXT,
    synced_at TIMESTAMPTZ,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    connected_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Repositories the user has contributed to. Nothing is pulled from a
-- repository until the user selects it.
CREATE TABLE IF NOT EXISTS github_repos (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    user_id BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    full_name TEXT NOT NULL,
    owner TEXT NOT NULL,
    owner_type TEXT NOT NULL DEFAULT 'User',
    is_private BOOLEAN NOT NULL DEFAULT false,
    is_fork BOOLEAN NOT NULL DEFAULT false,
    description TEXT,
    -- Commits by the connected user; NULL until counted.
    commit_count INTEGER,
    last_commit_at TIMESTAMPTZ,
    selected BOOLEAN NOT NULL DEFAULT false,
    synced_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, full_name)
);

-- The user's commits and merged pull requests in selected repositories.
CREATE TABLE IF NOT EXISTS github_contributions (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    repo_id BIGINT NOT NULL REFERENCES github_repos (id) ON DELETE CASCADE,
    kind TEXT NOT NULL, -- commit | pull_request
    ref TEXT NOT NULL,  -- commit SHA or pull request number
    title TEXT NOT NULL,
    body TEXT,
    url TEXT NOT NULL,
    happened_at TIMESTAMPTZ NOT NULL,
    UNIQUE (repo_id, kind, ref)
);

CREATE INDEX IF NOT EXISTS idx_github_contributions_repo_time
    ON github_contributions (repo_id, happened_at);

-- One brag document per organisation or personal project.
-- status: requested -> running -> done | failed
CREATE TABLE IF NOT EXISTS brag_documents (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    user_id BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- Organisation login, or owner/name for a personal repository.
    scope TEXT NOT NULL,
    scope_kind TEXT NOT NULL DEFAULT 'org', -- org | repo
    -- Company on the CV this work belongs to; set by the user.
    cv_company TEXT,
    status TEXT NOT NULL DEFAULT 'requested',
    markdown TEXT,
    stats JSONB,
    error TEXT,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    generated_at TIMESTAMPTZ,
    UNIQUE (user_id, scope)
);
