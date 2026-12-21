CREATE TEMP TABLE job_pause_downgrade_guard (
    active_pause INTEGER CHECK (active_pause = 0)
);
INSERT INTO job_pause_downgrade_guard (active_pause)
SELECT 1 WHERE EXISTS (SELECT 1 FROM job_pauses);
DROP TABLE job_pause_downgrade_guard;

DROP TABLE job_pauses;
ALTER TABLE jobs DROP COLUMN operation_id;
ALTER TABLE jobs DROP COLUMN lane;
ALTER TABLE jobs DROP COLUMN claims;
