ALTER TABLE connectors ADD COLUMN removal_state TEXT NOT NULL DEFAULT ''
    CHECK (removal_state IN ('', 'removing', 'removed'));

UPDATE connectors SET removal_state = 'removing'
WHERE EXISTS (
    SELECT 1 FROM connector_lifecycle_runs
    WHERE connectors.kind = 'x-' || connector_lifecycle_runs.install_id
      AND stage = 'remove' AND finished_at IS NULL
);
