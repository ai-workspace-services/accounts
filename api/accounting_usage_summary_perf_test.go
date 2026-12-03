package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"account/internal/store"
)

type delayedUsageSummaryStore struct {
	store.Store
	trafficDelay time.Duration
	walletDelay  time.Duration
	quotaDelay   time.Duration
	profileDelay time.Duration
	trafficErr   error
	summaries    []store.AccountTrafficNodeSummary
	usdBalance   float64
}

func (d *delayedUsageSummaryStore) SummarizeTrafficMinuteBucketsByAccount(ctx context.Context, accountUUID string, start, end time.Time) ([]store.AccountTrafficNodeSummary, error) {
	if d.trafficDelay > 0 {
		time.Sleep(d.trafficDelay)
	}
	if d.trafficErr != nil {
		return nil, d.trafficErr
	}
	if d.summaries != nil {
		return d.summaries, nil
	}
	return nil, nil
}

func (d *delayedUsageSummaryStore) CountTrafficMinuteBuckets(ctx context.Context) (int64, error) {
	return int64(len(d.summaries)), nil
}

func (d *delayedUsageSummaryStore) GetWalletBalance(ctx context.Context, accountUUID, currency string) (float64, error) {
	if d.walletDelay > 0 {
		time.Sleep(d.walletDelay)
	}
	if currency == "USD" {
		return d.usdBalance, nil
	}
	return d.Store.GetWalletBalance(ctx, accountUUID, currency)
}

func (d *delayedUsageSummaryStore) GetAccountQuotaState(ctx context.Context, accountUUID string) (*store.AccountQuotaState, error) {
	if d.quotaDelay > 0 {
		time.Sleep(d.quotaDelay)
	}
	return d.Store.GetAccountQuotaState(ctx, accountUUID)
}

func (d *delayedUsageSummaryStore) GetAccountBillingProfile(ctx context.Context, accountUUID string) (*store.AccountBillingProfile, error) {
	if d.profileDelay > 0 {
		time.Sleep(d.profileDelay)
	}
	return d.Store.GetAccountBillingProfile(ctx, accountUUID)
}

func TestAccountUsageSummaryRunsIndependentReadsConcurrently(t *testing.T) {
	gin.SetMode(gin.TestMode)

	base := store.NewMemoryStore()
	ctx := context.Background()
	user := &store.User{
		Name:          "Concurrent Usage User",
		Email:         "concurrent-usage@example.com",
		PasswordHash:  "hashed",
		EmailVerified: true,
		Role:          store.RoleUser,
		Level:         store.LevelUser,
		Active:        true,
		ProxyUUID:     "concurrent-usage-uuid",
	}
	if err := base.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := base.CreateSession(ctx, "concurrent-usage-session", user.ID, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("create session: %v", err)
	}

	wrapped := &delayedUsageSummaryStore{
		Store:        base,
		trafficDelay: 60 * time.Millisecond,
		walletDelay:  60 * time.Millisecond,
		quotaDelay:   60 * time.Millisecond,
		profileDelay: 60 * time.Millisecond,
		usdBalance:   12.5,
		summaries: []store.AccountTrafficNodeSummary{
			{
				NodeID:        "node-1",
				RoutingPool:   "Pro-EC2-Pool",
				UplinkBytes:   100,
				DownlinkBytes: 200,
				TotalBytes:    300,
			},
		},
	}

	router := gin.New()
	RegisterRoutes(router, WithStore(wrapped), WithEmailVerification(false))
	req := httptest.NewRequest(http.MethodGet, "/api/account/usage/summary", nil)
	req.Header.Set("Authorization", "Bearer concurrent-usage-session")
	rec := httptest.NewRecorder()

	started := time.Now()
	router.ServeHTTP(rec, req)
	elapsed := time.Since(started)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if elapsed >= 180*time.Millisecond {
		t.Fatalf("expected concurrent reads (<180ms for 4x60ms), took %v", elapsed)
	}

	var payload struct {
		TotalBytes        int64                       `json:"totalBytes"`
		UplinkBytes       int64                       `json:"uplinkBytes"`
		DownlinkBytes     int64                       `json:"downlinkBytes"`
		CurrentBalanceUSD float64                     `json:"currentBalanceUsd"`
		PoolBreakdown     map[string]poolUsageSummary `json:"poolUsageBreakdown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if payload.TotalBytes != 300 || payload.UplinkBytes != 100 || payload.DownlinkBytes != 200 {
		t.Fatalf("unexpected traffic totals: %+v", payload)
	}
	if payload.CurrentBalanceUSD != 12.5 {
		t.Fatalf("expected currentBalanceUsd=12.5, got %v", payload.CurrentBalanceUSD)
	}
	if payload.PoolBreakdown["Pro-EC2-Pool"].TotalBytes != 300 {
		t.Fatalf("unexpected pool breakdown: %+v", payload.PoolBreakdown)
	}
}

func TestAccountUsageSummaryReturns500OnTrafficSummaryError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	base := store.NewMemoryStore()
	ctx := context.Background()
	user := &store.User{
		Name:          "Error Usage User",
		Email:         "error-usage@example.com",
		PasswordHash:  "hashed",
		EmailVerified: true,
		Role:          store.RoleUser,
		Level:         store.LevelUser,
		Active:        true,
		ProxyUUID:     "error-usage-uuid",
	}
	if err := base.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := base.CreateSession(ctx, "error-usage-session", user.ID, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("create session: %v", err)
	}

	wrapped := &delayedUsageSummaryStore{
		Store:      base,
		trafficErr: errors.New("db query failed"),
	}
	router := gin.New()
	RegisterRoutes(router, WithStore(wrapped), WithEmailVerification(false))
	req := httptest.NewRequest(http.MethodGet, "/api/account/usage/summary", nil)
	req.Header.Set("Authorization", "Bearer error-usage-session")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}
