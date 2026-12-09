-- Internet none is rebuilt. Every stored 'none' has run open since it was
-- switched off, so each one resets to inherit/open; nothing changes at runtime.
-- build_internet: '' = builds keep the network, 'none' = the build has none.
UPDATE tiles SET internet = '' WHERE internet = 'none';
UPDATE orgs SET settings = json_remove(settings, '$.internet')
  WHERE CASE WHEN json_valid(settings) THEN json_extract(settings, '$.internet') END = 'none';
UPDATE stacks SET settings = json_remove(settings, '$.internet')
  WHERE CASE WHEN json_valid(settings) THEN json_extract(settings, '$.internet') END = 'none';
UPDATE environments SET settings = json_remove(settings, '$.internet')
  WHERE CASE WHEN json_valid(settings) THEN json_extract(settings, '$.internet') END = 'none';
UPDATE settings SET value = json_remove(value, '$.internet')
  WHERE key = 'defaults' AND CASE WHEN json_valid(value) THEN json_extract(value, '$.internet') END = 'none';
ALTER TABLE tiles ADD COLUMN build_internet TEXT NOT NULL DEFAULT '';
