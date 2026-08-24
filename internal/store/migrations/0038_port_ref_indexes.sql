-- Ports are looked up and cleaned up by their soft references: NIC delete
-- clears nic_id, and port delete / link rewiring clear peer_port_id.
CREATE INDEX idx_ports_nic ON ports (nic_id);
CREATE INDEX idx_ports_peer ON ports (peer_port_id);
