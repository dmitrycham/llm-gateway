-- Model prices for the cost of every provider attempt and for budget reservations (LGW-59,
-- spec §6.3, §8.1). Grants come from the default privileges of 000001.
--
-- A price applies to a provider's own model name (llm_usage_events.model), never to a
-- catalog alias. The lookup takes the exact model row over the provider's '*' row, and of
-- those the latest valid_from that is not in the future. Prices are USD per million
-- tokens; cache write and cache read tokens have their own prices.
CREATE TABLE gateway.model_prices (
    id                     uuid PRIMARY KEY DEFAULT uuidv7(),
    provider               text NOT NULL,
    -- '*' prices every model of the provider; an exact model row wins over it.
    model                  text NOT NULL,
    valid_from             timestamptz NOT NULL,
    input_per_1m_usd       numeric(12, 6) NOT NULL CHECK (input_per_1m_usd >= 0),
    output_per_1m_usd      numeric(12, 6) NOT NULL CHECK (output_per_1m_usd >= 0),
    cache_write_per_1m_usd numeric(12, 6) NOT NULL CHECK (cache_write_per_1m_usd >= 0),
    cache_read_per_1m_usd  numeric(12, 6) NOT NULL CHECK (cache_read_per_1m_usd >= 0),
    pricing_source         text NOT NULL CHECK (pricing_source IN ('list', 'local')),
    created_at             timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, model, valid_from),
    -- A local price is zero by definition (spec §6.3): API price, not infrastructure cost.
    CHECK (pricing_source <> 'local' OR (input_per_1m_usd = 0 AND output_per_1m_usd = 0
           AND cache_write_per_1m_usd = 0 AND cache_read_per_1m_usd = 0))
);

-- The Claude prices are the list prices of platform.claude.com/docs/en/about-claude/pricing
-- as of 2026-12-18. The cache write price is the 5-minute one: the gateway sends no
-- cache_control yet. A price change is a new row with a later valid_from, never an UPDATE:
-- old usage rows keep their price_id, and so the price they were charged.
INSERT INTO gateway.model_prices
    (provider, model, valid_from, input_per_1m_usd, output_per_1m_usd,
     cache_write_per_1m_usd, cache_read_per_1m_usd, pricing_source)
VALUES
    ('anthropic', 'claude-opus-5-5',   '2026-01-01 00:00:00+00', 4, 20, 5,    0.20, 'list'),
    ('anthropic', 'claude-sonnet-5-5', '2026-01-01 00:00:00+00', 2, 10, 2.50, 0.10, 'list'),
    ('ollama',    '*',                 '2026-01-01 00:00:00+00', 0, 0,  0,    0,    'local'),
    ('mock',      '*',                 '2026-01-01 00:00:00+00', 0, 0,  0,    0,    'local');
