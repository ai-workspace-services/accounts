package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"account/internal/store"
	"github.com/gin-gonic/gin"
)

func TestReferralCampaignAdministrationAndPublicContract(t *testing.T) {
	h := newReferralContractHarness(t)
	_, member := h.user(t, "campaign-member", "Campaign member", "campaign-member@example.test", store.RoleUser)
	_, admin := h.user(t, "campaign-admin", "Campaign admin", "campaign-admin@example.test", store.RoleAdmin, permissionAdminBillingMoneyWrite)
	endpoint := "/api/auth/admin/referrals/campaign"
	for _, token := range []string{"", member} {
		rec := referralContractRequest(t, h.router, http.MethodPut, endpoint, token, []byte(`{"enabled":false,"reason":"close"}`))
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("unauthorized campaign mutation: %d", rec.Code)
		}
	}
	for _, body := range []string{
		`{"reason":"missing enabled"}`,
		`{"enabled":true,"reason":""}`,
		`{"enabled":true,"startsAt":"2030-02-01T00:00:00+08:00","endsAt":"2030-01-01T00:00:00+08:00","reason":"invalid bounds"}`,
		`{"enabled":true,"startsAt":"not-a-date","reason":"invalid date"}`,
	} {
		if rec := referralContractRequest(t, h.router, http.MethodPut, endpoint, admin, []byte(body)); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid configuration accepted: %d %s", rec.Code, rec.Body.String())
		}
	}
	configure := func(body string) store.ReferralCampaign {
		t.Helper()
		rec := referralContractRequest(t, h.router, http.MethodPut, endpoint, admin, []byte(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("configure: %d %s", rec.Code, rec.Body.String())
		}
		var reply struct {
			Campaign store.ReferralCampaign `json:"campaign"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Campaign
	}
	closed := configure(`{"enabled":false,"startsAt":null,"endsAt":null,"reason":"pause campaign","revision":999,"effectiveAt":"2000-01-01T00:00:00Z"}`)
	if closed.Enabled || closed.Revision != 2 || closed.EffectiveAt.Before(time.Now().Add(-time.Minute)) {
		t.Fatal("client rewrote server-owned campaign history")
	}
	public := referralContractRequest(t, h.router, http.MethodGet, "/api/referrals/campaign", "", nil)
	if public.Code != http.StatusOK || !strings.Contains(public.Body.String(), `"active":false`) || strings.Contains(public.Body.String(), "pause campaign") || strings.Contains(public.Body.String(), "actorId") || public.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("public campaign contract leaked audit data or stale state: %d %s", public.Code, public.Body.String())
	}
	opened := configure(`{"enabled":true,"startsAt":null,"endsAt":null,"reason":"open without fixed dates"}`)
	if !opened.Active(time.Now()) || opened.Revision != 3 || opened.StartsAt != nil || opened.EndsAt != nil {
		t.Fatal("unbounded activity did not open")
	}
	if rec := referralContractRequest(t, h.router, http.MethodGet, "/api/auth/referrals", member, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active":true`) {
		t.Fatalf("overview does not use configured campaign: %d %s", rec.Code, rec.Body.String())
	}
	if rec := referralContractRequest(t, h.router, http.MethodGet, endpoint, admin, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "open without fixed dates") {
		t.Fatal("administrator cannot read current audited configuration")
	}
}

func TestReferralCampaignOpenClosePreservesDefinedDates(t *testing.T) {
	h := newReferralContractHarness(t)
	_, admin := h.user(t, "campaign-switch-admin", "Campaign switch admin", "campaign-switch@example.test", store.RoleAdmin, permissionAdminBillingMoneyWrite)
	endpoint := "/api/auth/admin/referrals/campaign"
	rec := referralContractRequest(t, h.router, http.MethodPut, endpoint, admin, []byte(`{"enabled":false,"startsAt":"2030-01-01T00:00:00+08:00","endsAt":"2030-02-01T00:00:00+08:00","reason":"define future activity"}`))
	if rec.Code != http.StatusOK {
		t.Fatal("cannot define future activity")
	}
	for _, action := range []string{"open", "close", "open"} {
		rec = referralContractRequest(t, h.router, http.MethodPost, endpoint+"/"+action, admin, []byte(`{"reason":"operational switch"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d", action, rec.Code)
		}
		var reply struct {
			Campaign store.ReferralCampaign `json:"campaign"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Campaign.StartsAt == nil || reply.Campaign.EndsAt == nil || reply.Campaign.StartsAt.UTC().Format(time.RFC3339) != "2029-12-31T16:00:00Z" || reply.Campaign.EndsAt.UTC().Format(time.RFC3339) != "2030-01-31T16:00:00Z" || reply.Campaign.Enabled != (action == "open") {
			t.Fatal("switch changed the defined schedule")
		}
	}
}

type stubReferralCampaignStore struct {
	store.Store
	getFn func(context.Context, time.Time) (*store.ReferralCampaign, error)
}

func (s *stubReferralCampaignStore) GetReferralCampaign(ctx context.Context, at time.Time) (*store.ReferralCampaign, error) {
	return s.getFn(ctx, at)
}

func (s *stubReferralCampaignStore) ConfigureReferralCampaign(ctx context.Context, c *store.ReferralCampaign) (*store.ReferralCampaign, error) {
	return s.Store.(store.ReferralCampaignStore).ConfigureReferralCampaign(ctx, c)
}

func (s *stubReferralCampaignStore) GetReferralRewardCampaign(ctx context.Context, rewardID string) (*store.ReferralCampaign, error) {
	return s.Store.(store.ReferralCampaignStore).GetReferralRewardCampaign(ctx, rewardID)
}

func parseStructuredLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal slog line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func findLogRecordByMsg(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

func TestPublicReferralCampaignThreeStatesAndTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	runRequest := func(t *testing.T, getFn func(context.Context, time.Time) (*store.ReferralCampaign, error)) (int, string, http.Header, []map[string]any) {
		t.Helper()
		var logBuf bytes.Buffer
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		st := &stubReferralCampaignStore{
			Store: store.NewMemoryStore(),
			getFn: getFn,
		}
		router := gin.New()
		RegisterRoutes(router, WithStore(st))
		rec := referralContractRequest(t, router, http.MethodGet, "/api/referrals/campaign", "", nil)
		return rec.Code, rec.Body.String(), rec.Header(), parseStructuredLogRecords(t, logBuf.String())
	}

	t.Run("ErrReferralNotFound returns 503 with config_missing structured log", func(t *testing.T) {
		status, body, _, logs := runRequest(t, func(ctx context.Context, _ time.Time) (*store.ReferralCampaign, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("expected referral campaign read context to carry a timeout deadline")
			}
			return nil, store.ErrReferralNotFound
		})
		if status == http.StatusOK {
			t.Fatalf("must never swallow 5xx into 200; got status=%d body=%s", status, body)
		}
		if status != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d body=%s", status, body)
		}
		var resp map[string]string
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp["error"] != "campaign_unavailable" || resp["message"] != "referral campaign configuration is unavailable" {
			t.Fatalf("unexpected error payload: %+v", resp)
		}
		if strings.Contains(body, store.ErrReferralNotFound.Error()) {
			t.Fatalf("response leaked internal error text: %s", body)
		}

		entry := findLogRecordByMsg(logs, "referral_campaign_unavailable")
		if entry == nil {
			t.Fatalf("expected referral_campaign_unavailable log entry, got %+v", logs)
		}
		if findLogRecordByMsg(logs, "api_error") != nil || len(logs) != 1 {
			t.Fatalf("expected single structured log without duplicate api_error, got %+v", logs)
		}
		if entry["level"] != "ERROR" || entry["error_category"] != referralCampaignErrConfigMissing {
			t.Fatalf("unexpected log category/level: %+v", entry)
		}
		if entry["status"] != float64(http.StatusServiceUnavailable) || entry["path"] != "/api/referrals/campaign" || entry["method"] != http.MethodGet {
			t.Fatalf("missing HTTP metadata in log: %+v", entry)
		}
		if errStr, _ := entry["err"].(string); !strings.Contains(errStr, store.ErrReferralNotFound.Error()) {
			t.Fatalf("expected underlying ErrReferralNotFound in log err, got %q", errStr)
		}
	})

	t.Run("real DB error returns 503 with db_error structured log and no internal leak", func(t *testing.T) {
		dbErr := errors.New("ERROR: permission denied for table referral_campaign_revisions (SQLSTATE 42501)")
		status, body, _, logs := runRequest(t, func(context.Context, time.Time) (*store.ReferralCampaign, error) {
			return nil, dbErr
		})
		if status == http.StatusOK {
			t.Fatalf("must never swallow 5xx into 200; got status=%d body=%s", status, body)
		}
		if status != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d body=%s", status, body)
		}
		var resp map[string]string
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp["error"] != "campaign_unavailable" {
			t.Fatalf("unexpected error payload: %+v", resp)
		}
		for _, leaked := range []string{"permission denied", "referral_campaign_revisions", "42501"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("response leaked internal DB detail %q: %s", leaked, body)
			}
		}

		entry := findLogRecordByMsg(logs, "referral_campaign_unavailable")
		if entry == nil {
			t.Fatalf("expected referral_campaign_unavailable log entry, got %+v", logs)
		}
		if entry["level"] != "ERROR" || entry["error_category"] != referralCampaignErrDBError {
			t.Fatalf("unexpected log category/level: %+v", entry)
		}
		if entry["error_category"] == referralCampaignErrConfigMissing {
			t.Fatalf("real DB error must be distinguishable from config_missing: %+v", entry)
		}
		if entry["status"] != float64(http.StatusServiceUnavailable) || entry["path"] != "/api/referrals/campaign" || entry["method"] != http.MethodGet {
			t.Fatalf("missing HTTP metadata in log: %+v", entry)
		}
		if errStr, _ := entry["err"].(string); !strings.Contains(errStr, "permission denied for table referral_campaign_revisions") {
			t.Fatalf("expected underlying DB error in log err, got %q", errStr)
		}
	})

	t.Run("DB timeout returns 503 with db_timeout structured log", func(t *testing.T) {
		origTimeout := referralCampaignReadTimeout
		referralCampaignReadTimeout = 25 * time.Millisecond
		t.Cleanup(func() { referralCampaignReadTimeout = origTimeout })

		status, body, _, logs := runRequest(t, func(ctx context.Context, _ time.Time) (*store.ReferralCampaign, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if status == http.StatusOK {
			t.Fatalf("must never swallow timeout 5xx into 200; got status=%d body=%s", status, body)
		}
		if status != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on timeout, got %d body=%s", status, body)
		}
		if strings.Contains(body, "deadline exceeded") {
			t.Fatalf("response leaked internal timeout error: %s", body)
		}

		entry := findLogRecordByMsg(logs, "referral_campaign_unavailable")
		if entry == nil {
			t.Fatalf("expected referral_campaign_unavailable log entry, got %+v", logs)
		}
		if entry["error_category"] != referralCampaignErrDBTimeout {
			t.Fatalf("expected db_timeout category, got %+v", entry)
		}
		if errStr, _ := entry["err"].(string); !strings.Contains(errStr, context.DeadlineExceeded.Error()) {
			t.Fatalf("expected context deadline exceeded in log err, got %q", errStr)
		}
		if findLogRecordByMsg(logs, "api_error") != nil || len(logs) != 1 {
			t.Fatalf("expected single structured log without duplicate api_error, got %+v", logs)
		}
	})

	t.Run("client cancel returns 503 with WARN context_canceled log and no duplicate ERROR", func(t *testing.T) {
		status, body, _, logs := runRequest(t, func(context.Context, time.Time) (*store.ReferralCampaign, error) {
			return nil, context.Canceled
		})
		if status != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on context canceled, got %d body=%s", status, body)
		}
		if findLogRecordByMsg(logs, "api_error") != nil || len(logs) != 1 {
			t.Fatalf("expected single WARN log without duplicate api_error, got %+v", logs)
		}
		entry := findLogRecordByMsg(logs, "referral_campaign_unavailable")
		if entry == nil || entry["level"] != "WARN" || entry["error_category"] != referralCampaignErrContextCanceled {
			t.Fatalf("expected WARN context_canceled log entry, got %+v", entry)
		}
	})

	t.Run("success returns 200 with unchanged contract and no error log", func(t *testing.T) {
		start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		end := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
		status, body, header, logs := runRequest(t, func(context.Context, time.Time) (*store.ReferralCampaign, error) {
			return &store.ReferralCampaign{
				Revision:    7,
				Enabled:     true,
				StartsAt:    &start,
				EndsAt:      &end,
				EffectiveAt: start,
				ActorUUID:   "internal-actor-id",
				Reason:      "internal audit reason",
			}, nil
		})
		if status != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", status, body)
		}
		if header.Get("Cache-Control") != "no-store" {
			t.Fatalf("expected Cache-Control=no-store, got %q", header.Get("Cache-Control"))
		}
		var reply struct {
			Campaign struct {
				Revision        int64      `json:"revision"`
				Enabled         bool       `json:"enabled"`
				Active          bool       `json:"active"`
				StartsAt        *time.Time `json:"startsAt"`
				EndsAt          *time.Time `json:"endsAt"`
				CashbackBps     int        `json:"cashbackBps"`
				AnnualBonusDays int        `json:"annualBonusDays"`
			} `json:"campaign"`
		}
		if err := json.Unmarshal([]byte(body), &reply); err != nil {
			t.Fatalf("decode success response: %v", err)
		}
		if reply.Campaign.Revision != 7 || !reply.Campaign.Enabled || !reply.Campaign.Active || reply.Campaign.CashbackBps != 1000 || reply.Campaign.AnnualBonusDays != 30 {
			t.Fatalf("unexpected success payload: %+v", reply.Campaign)
		}
		if strings.Contains(body, "internal audit reason") || strings.Contains(body, "internal-actor-id") {
			t.Fatalf("success payload leaked internal audit fields: %s", body)
		}
		if entry := findLogRecordByMsg(logs, "referral_campaign_unavailable"); entry != nil {
			t.Fatalf("did not expect error log on success, got %+v", entry)
		}
	})
}
