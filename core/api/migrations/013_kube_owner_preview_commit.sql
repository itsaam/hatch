ALTER TABLE kube_operations
    ADD COLUMN IF NOT EXISTS owner_selection_id BIGINT,
    ADD COLUMN IF NOT EXISTS owner_selection_sha TEXT;

CREATE TABLE IF NOT EXISTS preview_command_activation (
    singleton BOOLEAN PRIMARY KEY CHECK (singleton),
    enabled_at TIMESTAMPTZ NOT NULL
);

INSERT INTO preview_command_activation (singleton, enabled_at)
VALUES (true, date_trunc('second', NOW())) ON CONFLICT DO NOTHING;
