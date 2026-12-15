-- The public IPv4 stackr found for a node behind a router (address watch).
-- public_ip stays the typed (fixed) address; found_ip is read only when it is empty.
ALTER TABLE nodes ADD COLUMN found_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN found_at DATETIME;
