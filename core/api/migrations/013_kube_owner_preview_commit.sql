ALTER TABLE kube_pull_request_events
    ADD COLUMN IF NOT EXISTS owner_approved_sha TEXT;

UPDATE kube_pull_request_events
SET owner_approved_sha = head_sha
WHERE owner_approved_at IS NOT NULL AND owner_approved_sha IS NULL;
