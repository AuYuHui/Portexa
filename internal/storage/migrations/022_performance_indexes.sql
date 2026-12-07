-- Performance indexes for history range scans, cash-flow filtering, market
-- rest checks, coverage run aggregation, recovery cleanup, and session pruning.
CREATE INDEX IF NOT EXISTS history_order_event_time
    ON history_order_revisions(account_id, event_time_wall, ticket, revision);

-- SQLite cannot infer that `command = 6` implies `command IN (6, 7)`, so
-- balance-only queries need dedicated partial indexes.
CREATE INDEX IF NOT EXISTS history_funds_command6_page
    ON history_order_revisions(account_id, unit_revision, native_currency, event_time_wall DESC, ticket DESC)
    WHERE command = 6;

CREATE INDEX IF NOT EXISTS history_funds_command6_time
    ON history_order_revisions(account_id, event_time_wall, ticket)
    WHERE command = 6;

-- Covering partial index for recent trade symbols checked inside the write lock.
CREATE INDEX IF NOT EXISTS history_order_recent_trades
    ON history_order_revisions(account_id, unit_revision, event_time_wall DESC, ticket DESC, revision, symbol, command, mt5_deal_type, source_run_id)
    WHERE command IN (0, 1);

CREATE INDEX IF NOT EXISTS history_mt5_order_ticket
    ON history_order_revisions(account_id, mt5_order_ticket, ticket)
    WHERE mt5_order_ticket IS NOT NULL;

CREATE INDEX IF NOT EXISTS history_runs_succeeded_reason
    ON history_runs(account_id, coverage_id, completion_reason, started_at_ms DESC)
    WHERE state = 'succeeded';

CREATE INDEX IF NOT EXISTS history_runs_succeeded_coverage
    ON history_runs(account_id, coverage_id, started_at_ms DESC)
    WHERE state = 'succeeded';

CREATE INDEX IF NOT EXISTS history_runs_failed_ids
    ON history_runs(id)
    WHERE state IN ('failed', 'canceled', 'interrupted');

CREATE INDEX IF NOT EXISTS sessions_revoked
    ON sessions(revoked_at_ms)
    WHERE revoked_at_ms IS NOT NULL;
