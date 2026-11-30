-- +goose Up
-- The allocation cursor of a subnet: the address the subnet handed out last.
-- The next launch takes the next free address after it, wrapping round, so an
-- address an instance just released is not handed out again until the subnet
-- has cycled through every other one. dnsmasq keeps a DHCP lease after its
-- guest is gone, until the lease expires, and refuses to offer a leased address
-- to another MAC: a new guest given the lowest free address, freed a minute
-- ago, would get no address at all (04-libvirt-integration.md section 6.4).
-- NULL until the subnet's first allocation; the next one then starts at the
-- lowest usable address.
ALTER TABLE subnets ADD COLUMN last_allocated_ip TEXT;

-- +goose Down
ALTER TABLE subnets DROP COLUMN last_allocated_ip;
