-- Firewall rules per tile. published_allow: who may reach the published
-- ports, one entry per line; '' = not set = anyone (today's behaviour).
-- internet: '' = inherit, 'open' or 'none'.
ALTER TABLE tiles ADD COLUMN published_allow TEXT NOT NULL DEFAULT '';
ALTER TABLE tiles ADD COLUMN internet TEXT NOT NULL DEFAULT '';
