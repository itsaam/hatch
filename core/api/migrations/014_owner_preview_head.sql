CREATE TABLE IF NOT EXISTS owner_preview_heads (
    repo_full_name TEXT NOT NULL,
    pr_number INTEGER NOT NULL,
    installation_id BIGINT NOT NULL,
    head_ref TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    source_at TIMESTAMPTZ NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (repo_full_name, pr_number)
);

ALTER TABLE kube_operations ADD COLUMN IF NOT EXISTS owner_verified_id BIGINT;
ALTER TABLE kube_chatops_commands ADD COLUMN IF NOT EXISTS owner_retry_notified BOOLEAN;
