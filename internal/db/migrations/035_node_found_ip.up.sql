-- The public IPv4 stackr found for a node behind a router (address watch).
-- public_ip stays the typed (fixed) address; found_ip is read only when it is empty.
ALTER TABLE nodes ADD COLUMN found_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN found_at DATETIME;
-- address_off: stackr does not follow the node's address. Every node that
-- exists now keeps the behaviour of the last release until an admin picks
-- Automatic on it; nodes made later start at 0 (Automatic).
ALTER TABLE nodes ADD COLUMN address_off INTEGER NOT NULL DEFAULT 0;
UPDATE nodes SET address_off = 1;
