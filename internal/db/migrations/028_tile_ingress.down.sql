ALTER TABLE dns_records DROP COLUMN options;
ALTER TABLE dns_domains DROP COLUMN facts;
ALTER TABLE dns_domains DROP COLUMN tile_ingress;
ALTER TABLE domains DROP COLUMN tile_ingress;
