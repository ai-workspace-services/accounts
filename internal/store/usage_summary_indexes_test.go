package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUsageSummaryIndexesMigrationExistsAndIsIdempotent(t *testing.T) {
	upPath := filepath.Join("..", "..", "sql", "migrations", "2026120301_usage_summary_indexes.up.sql")
	downPath := filepath.Join("..", "..", "sql", "migrations", "2026120301_usage_summary_indexes.down.sql")

	upRaw, err := os.ReadFile(upPath)
	if err != nil {
		t.Fatalf("read up migration: %v", err)
	}
	downRaw, err := os.ReadFile(downPath)
	if err != nil {
		t.Fatalf("read down migration: %v", err)
	}

	upSQL := string(upRaw)
	for _, required := range []string{
		"CREATE INDEX IF NOT EXISTS idx_billing_ledger_wallet_usd_account",
		"ON public.billing_ledger (account_uuid)",
		"INCLUDE (amount_delta)",
		"WHERE entry_type = 'wallet_usd'",
		"CREATE INDEX IF NOT EXISTS idx_traffic_minute_buckets_account_summary",
		"ON public.traffic_minute_buckets (account_uuid)",
		"INCLUDE (node_id, routing_pool, uplink_bytes, downlink_bytes, total_bytes, bucket_start)",
	} {
		if !strings.Contains(upSQL, required) {
			t.Fatalf("up migration missing %q", required)
		}
	}

	downSQL := string(downRaw)
	for _, required := range []string{
		"DROP INDEX IF EXISTS public.idx_traffic_minute_buckets_account_summary",
		"DROP INDEX IF EXISTS public.idx_billing_ledger_wallet_usd_account",
	} {
		if !strings.Contains(downSQL, required) {
			t.Fatalf("down migration missing %q", required)
		}
	}
}
