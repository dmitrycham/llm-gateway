-- Lost: what the sites have spent and reserved, and the site_id of usage rows. The limits of
-- sites in gateway.budget_limits stay: 000010 allows them, and they are configuration.
DROP INDEX gateway.budget_reservations_site_period_id_idx;
ALTER TABLE gateway.budget_reservations DROP CONSTRAINT budget_reservations_site_check;
ALTER TABLE gateway.budget_reservations
    DROP COLUMN site_period_id,
    DROP COLUMN site_id;
-- A reservation that is open now loses the link to its site period, so it could never
-- release its amount there: after a new up, the day would keep it reserved.
DELETE FROM gateway.budget_periods WHERE scope_type = 'site';
ALTER TABLE gateway.llm_usage_events DROP COLUMN site_id;
