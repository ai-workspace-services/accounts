-- 2026120301_usage_summary_indexes.up.sql
--
-- Add covering indexes for GET /api/account/usage/summary slow SQLs:
-- 1. Partial covering index for wallet_usd balance sum on public.billing_ledger
-- 2. Covering index for per-account node/routing_pool aggregation on public.traffic_minute_buckets

CREATE INDEX IF NOT EXISTS idx_billing_ledger_wallet_usd_account
  ON public.billing_ledger (account_uuid)
  INCLUDE (amount_delta)
  WHERE entry_type = 'wallet_usd';

CREATE INDEX IF NOT EXISTS idx_traffic_minute_buckets_account_summary
  ON public.traffic_minute_buckets (account_uuid)
  INCLUDE (node_id, routing_pool, uplink_bytes, downlink_bytes, total_bytes, bucket_start);
