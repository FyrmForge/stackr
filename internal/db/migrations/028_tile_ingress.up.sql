-- Tile ingress: how visitors reach an address. domains.tile_ingress names
-- one ('' = the domain's default); dns_domains.tile_ingress is that default
-- ('' = direct); facts is what the connector reported about the domain (JSON
-- list); dns_records.options are the provider options set on a record (JSON
-- object, '' = none).
ALTER TABLE domains ADD COLUMN tile_ingress TEXT NOT NULL DEFAULT '';
ALTER TABLE dns_domains ADD COLUMN tile_ingress TEXT NOT NULL DEFAULT '';
ALTER TABLE dns_domains ADD COLUMN facts TEXT NOT NULL DEFAULT '[]';
ALTER TABLE dns_records ADD COLUMN options TEXT NOT NULL DEFAULT '';
