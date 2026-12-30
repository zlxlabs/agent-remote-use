UPDATE leases SET reclaim_reason = 'resource_lost' WHERE reclaim_reason = 'webbridge_lost';
UPDATE leases SET end_reason = 'resource_lost' WHERE end_reason = 'webbridge_lost';
UPDATE lease_resources SET reclaim_reason = 'resource_lost' WHERE reclaim_reason = 'webbridge_lost';
UPDATE resource_states SET reason = 'resource_lost' WHERE reason = 'webbridge_lost';
UPDATE reclaim_self_heal_audit SET original_reason = 'resource_lost' WHERE original_reason = 'webbridge_lost';
