-- 2026120301_usage_summary_indexes.down.sql

DROP INDEX IF EXISTS public.idx_traffic_minute_buckets_account_summary;
DROP INDEX IF EXISTS public.idx_billing_ledger_wallet_usd_account;
