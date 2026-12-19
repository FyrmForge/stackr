ALTER TABLE tiers ADD COLUMN tile_ingress TEXT NOT NULL DEFAULT '';
ALTER TABLE tiers ADD COLUMN placement_id TEXT REFERENCES placements (id) ON DELETE RESTRICT;
ALTER TABLE orgs ADD COLUMN pr_tile_ingress TEXT NOT NULL DEFAULT '';
ALTER TABLE environments ADD COLUMN pin_placement_id TEXT REFERENCES placements (id) ON DELETE RESTRICT;

-- An env that sits somewhere its stack, org and the default would not put it
-- keeps its place as an env pin (static envs only; no tier pins exist yet).
UPDATE environments SET pin_placement_id = placement_id
WHERE type = 'static' AND placement_id != '' AND placement_id IN (SELECT id FROM placements)
  AND placement_id IS NOT COALESCE(
    (SELECT s.placement_id FROM stacks s WHERE s.id = environments.stack_id),
    (SELECT o.placement_id FROM orgs o JOIN stacks s ON s.org_id = o.id WHERE s.id = environments.stack_id),
    (SELECT id FROM placements WHERE name = 'default'));
