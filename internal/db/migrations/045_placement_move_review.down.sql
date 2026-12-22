-- Older workers cannot recover these moves from the placement alone.
CREATE TEMP TABLE reviewed_move_downgrade_guard (
    unfinished_reviews INTEGER CHECK (unfinished_reviews = 0)
);
INSERT INTO reviewed_move_downgrade_guard
SELECT 1 WHERE EXISTS (SELECT 1 FROM placement_moves WHERE review <> '' AND state <> 'done');
DROP TABLE reviewed_move_downgrade_guard;

ALTER TABLE placement_moves DROP COLUMN pin_scope;
ALTER TABLE placement_moves DROP COLUMN review;
