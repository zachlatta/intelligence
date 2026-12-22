-- Seed official list API prices in model_prices so est_cost_usd is computed across
-- run_llm_usage, workflow_llm_usage, bot_llm_usage, and login_llm_usage_hourly.
--
-- effective_from is set to the start of December 2026 UTC so existing gateway_requests rows are priced.
-- It covers models used through the gateway that have a published list API price, not every model a
-- provider sells. Any other model, and a request with an empty model, stays unpriced (est_cost_usd
-- IS NULL). A new model or a changed price is a new row in a new migration.
--
-- Tier notes:
-- - Claude 5.5/5.6 cache_write_usd_per_mtok uses the standard 5-minute cache write rate.
-- - claude-haiku-5-5 uses the standard prompt tier (up to 100k tokens).
-- - OpenAI gpt-6.3-astra and gpt-6.2-sol use Standard short-context rates (30m cache write).
-- - Gemini 4 cache writes are $0/MTok under implicit caching until 2027-01-12.

INSERT INTO model_prices (
    provider,
    model,
    effective_from,
    input_usd_per_mtok,
    cache_write_usd_per_mtok,
    cache_read_usd_per_mtok,
    output_usd_per_mtok,
    source
) VALUES
    ('claude', 'claude-opus-5-6', timestamptz '2026-12-01 00:00:00 UTC', 4.0000, 5.0000, 0.2000, 20.0000,
     'https://platform.claude.com/docs/en/about-claude/pricing (checked 2026-12-22)'),
    ('claude', 'claude-opus-5-5', timestamptz '2026-12-01 00:00:00 UTC', 4.0000, 5.0000, 0.2000, 20.0000,
     'https://platform.claude.com/docs/en/about-claude/pricing (checked 2026-12-22)'),
    ('claude', 'claude-sonnet-5-5', timestamptz '2026-12-01 00:00:00 UTC', 2.0000, 2.5000, 0.1000, 10.0000,
     'https://platform.claude.com/docs/en/about-claude/pricing (checked 2026-12-22)'),
    ('claude', 'claude-haiku-5-5', timestamptz '2026-12-01 00:00:00 UTC', 0.1000, 0.1250, 0.0100, 0.5000,
     'https://platform.claude.com/docs/en/about-claude/pricing (checked 2026-12-22; <=100k prompt tier)'),
    ('codex', 'gpt-6.3-astra', timestamptz '2026-12-01 00:00:00 UTC', 8.0000, 10.0000, 0.4000, 40.0000,
     'https://developers.openai.com/api/docs/pricing (checked 2026-12-22; standard short-context tier)'),
    ('codex', 'gpt-6.2-sol', timestamptz '2026-12-01 00:00:00 UTC', 2.0000, 2.5000, 0.1000, 10.0000,
     'https://developers.openai.com/api/docs/pricing (checked 2026-12-22; standard short-context tier)'),
    ('antigravity', 'gemini-4-neon', timestamptz '2026-12-01 00:00:00 UTC', 3.0000, 0.0000, 0.1500, 15.0000,
     'https://ai.google.dev/gemini-api/docs/pricing (checked 2026-12-22; standard paid tier)'),
    ('antigravity', 'gemini-3.5-flash-lite', timestamptz '2026-12-01 00:00:00 UTC', 0.3000, 0.0000, 0.0300, 2.5000,
     'https://ai.google.dev/gemini-api/docs/pricing (checked 2026-12-22; standard paid tier)')
ON CONFLICT (provider, model, effective_from) DO NOTHING;
