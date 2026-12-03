package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"account/internal/store"
	"github.com/gin-gonic/gin"
)

type referralCampaignErrorStore struct {
	store.Store
	store.ReferralCampaignStore
	err error
}

func (s referralCampaignErrorStore) GetReferralCampaign(context.Context, time.Time) (*store.ReferralCampaign, error) {
	return nil, s.err
}

func TestPublicReferralCampaignUnavailableContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"no rows", store.ErrReferralNotFound},
		{"query failed", errors.New("pq: permission denied for table referral_campaign_revisions")},
		{"nil campaign without error", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := referralCampaignErrorStore{Store: store.NewMemoryStore(), err: tc.err}
			router := gin.New()
			RegisterRoutes(router, WithStore(st))

			rec := referralContractRequest(t, router, http.MethodGet, "/api/referrals/campaign", "", nil)
			const wantBody = `{"error":"campaign_unavailable","message":"referral campaign configuration is unavailable"}`
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != wantBody {
				t.Fatalf("GET campaign: got %d %s, want 503 %s", rec.Code, rec.Body.String(), wantBody)
			}
		})
	}
}

func TestReferralCampaignAtStoreUnavailable(t *testing.T) {
	// Embedding only Store hides the memory store's optional campaign methods.
	h := &handler{store: struct{ store.Store }{Store: store.NewMemoryStore()}}
	campaign, err := h.referralCampaignAt(context.Background(), time.Now().UTC())
	if campaign != nil || !errors.Is(err, errReferralCampaignStoreUnavailable) {
		t.Fatalf("referralCampaignAt: got (%v, %v), want nil campaign and store unavailable error", campaign, err)
	}
}
