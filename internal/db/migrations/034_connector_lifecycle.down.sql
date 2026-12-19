CREATE TEMP TABLE connector_lifecycle_downgrade_guard (
    open_runs INTEGER CHECK (open_runs = 0)
);
INSERT INTO connector_lifecycle_downgrade_guard (open_runs)
SELECT 1 WHERE EXISTS (SELECT 1 FROM connector_lifecycle_runs WHERE finished_at IS NULL);
DROP TABLE connector_lifecycle_downgrade_guard;

DROP TABLE connector_lifecycle_runs;
