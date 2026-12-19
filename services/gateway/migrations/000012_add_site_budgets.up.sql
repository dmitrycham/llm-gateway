-- Daily site budgets and the site of every usage row (LGW-67, spec §6.3, §6.4, §8.1).
--
-- A call with a site (X-Site-ID on internal chat) reserves in two periods: its workspace's
-- month and its site's day. One reservation row references both, and both hold the same
-- amounts, so the row stores them once. budget_limits and budget_periods have allowed
-- scope_type 'site' since 000010.
--
-- The tables change in the order a settlement writes them (reservation, period, usage row),
-- so this migration does not deadlock with the settlements of a gateway that still serves. A
-- Reserve locks the period before the reservation, so in the few milliseconds between the
-- two a deadlock stays possible; PostgreSQL then aborts one side, and nothing is half done.

ALTER TABLE gateway.budget_reservations
    ADD COLUMN site_id uuid,
    -- The site's period; budget_period_id stays the workspace's (or indexing) one.
    ADD COLUMN site_period_id uuid REFERENCES gateway.budget_periods (id),
    ADD CONSTRAINT budget_reservations_site_check
        CHECK ((site_id IS NULL) = (site_period_id IS NULL));

-- Backs the foreign key.
CREATE INDEX budget_reservations_site_period_id_idx
    ON gateway.budget_reservations (site_period_id) WHERE site_period_id IS NOT NULL;

-- NULL is a call without a site, or a row written before this migration. A column without a
-- default rewrites no rows. No index: nothing reads usage rows by site yet.
ALTER TABLE gateway.llm_usage_events ADD COLUMN site_id uuid;
