package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"account/internal/store"
	"github.com/gin-gonic/gin"
)

func TestSubscriptionCancellationPermanentLocalReplay(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{Name: "Cancel", Email: "cancel-review@example.invalid"}
	_ = st.CreateUser(ctx, u)
	sub := &store.Subscription{UserID: u.ID, Provider: "stripe", Kind: "subscription", ExternalID: "sub_cancel", Status: "active", PlanID: "PLUS"}
	_ = st.UpsertSubscription(ctx, sub)
	var posts atomic.Int32
	var scheduled atomic.Bool
	end := time.Now().Add(24 * time.Hour).Unix()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/subscriptions/sub_cancel" {
			t.Error("wrong target", r.URL)
			http.Error(w, "wrong target", 400)
			return
		}
		if r.Method == "POST" {
			posts.Add(1)
			_ = r.ParseForm()
			if r.Header.Get("Idempotency-Key") != "subscription-cancel:"+sub.ID || r.Form.Get("cancel_at_period_end") != "true" {
				t.Error("unstable cancellation")
			}
			scheduled.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"sub_cancel","status":"active","metadata":{"user_id":%q},"cancel_at_period_end":%t,"current_period_start":%d,"current_period_end":%d}`, u.ID, scheduled.Load(), end-30*24*3600, end)
	}))
	defer provider.Close()
	client := newStripeClient(StripeConfig{SecretKey: "sk_test_cancel"})
	client.apiBaseURL = provider.URL
	client.httpClient = provider.Client()
	h := &handler{store: st, stripe: client}
	for range 3 {
		if err := h.cancelStripeSubscription(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	if posts.Load() != 1 || sub.Status != "canceling" {
		t.Fatal("repeated cancellation", posts.Load(), sub.Status)
	}
	s, _ := st.GetSubscriptionLifecycle(ctx, u.ID)
	if s.PendingPlanID != "FREE" || s.EffectiveAt.Unix() != end || s.LastChangeAt != nil || s.OperationID != "" {
		t.Fatal(s)
	}
}

func TestSubscriptionCancelResumeRecancelAndPendingStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{Name: "Lifecycle User", Email: "lifecycle-resume@example.invalid", MFAEnabled: true}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, "resume-token", u.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sub := &store.Subscription{
		UserID:     u.ID,
		Provider:   "stripe",
		Kind:       "subscription",
		ExternalID: "sub_resume_cycle",
		Status:     "active",
		PlanID:     "PLUS-MONTHLY-2026",
		Meta:       map[string]any{"stripe_profile": "hk"},
	}
	if err := st.UpsertSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}

	var cancelAtPeriodEnd atomic.Bool
	var cancelCalls atomic.Int32
	var resumeCalls atomic.Int32
	end := time.Now().UTC().Add(15 * 24 * time.Hour).Unix()
	start := end - 30*24*3600

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/subscriptions/sub_resume_cycle" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"id":"sub_resume_cycle","status":"active","customer":"cus_1","latest_invoice":"in_1","metadata":{"user_id":%q},"cancel_at_period_end":%t,"current_period_start":%d,"current_period_end":%d,"items":{"data":[{"id":"si_1","quantity":1,"price":{"id":"price_plus"},"current_period_start":%d,"current_period_end":%d}]}}`, u.ID, cancelAtPeriodEnd.Load(), start, end, start, end)
		case r.URL.Path == "/subscriptions/sub_resume_cycle" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			switch r.Form.Get("cancel_at_period_end") {
			case "true":
				cancelCalls.Add(1)
				cancelAtPeriodEnd.Store(true)
			case "false":
				resumeCalls.Add(1)
				cancelAtPeriodEnd.Store(false)
			default:
				http.Error(w, "unexpected form", 400)
				return
			}
			fmt.Fprintf(w, `{"id":"sub_resume_cycle","status":"active","customer":"cus_1","latest_invoice":"in_1","metadata":{"user_id":%q},"cancel_at_period_end":%t,"current_period_start":%d,"current_period_end":%d,"items":{"data":[{"id":"si_1","quantity":1,"price":{"id":"price_plus"},"current_period_start":%d,"current_period_end":%d}]}}`, u.ID, cancelAtPeriodEnd.Load(), start, end, start, end)
		case r.URL.Path == "/invoices/in_1" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"id":"in_1","status":"paid","subscription":"sub_resume_cycle","customer":"cus_1"}`)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, 404)
		}
	}))
	defer provider.Close()

	router := gin.New()
	RegisterRoutes(router, WithStore(st), WithStripeProfiles("hk", map[string]StripeConfig{
		"hk": {
			Profile:    "hk",
			SecretKey:  "sk_test_resume",
			APIBaseURL: provider.URL,
		},
	}))

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer resume-token")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. Cancel subscription.
	w := doReq(http.MethodPost, "/api/auth/subscriptions/cancel", `{"externalId":"sub_resume_cycle"}`)
	if w.Code != http.StatusOK || cancelCalls.Load() != 1 {
		t.Fatalf("cancel failed: code=%d calls=%d body=%s", w.Code, cancelCalls.Load(), w.Body.String())
	}

	// 2. Pending endpoint MUST NOT return pending:true for a canceling subscription.
	pw := doReq(http.MethodGet, "/api/auth/stripe/subscription/pending", "")
	if pw.Code != http.StatusOK {
		t.Fatalf("pending failed: code=%d body=%s", pw.Code, pw.Body.String())
	}
	var pendingResp struct {
		Pending            bool   `json:"pending"`
		PlanID             string `json:"planId"`
		SubscriptionStatus string `json:"subscriptionStatus"`
		ExternalID         string `json:"externalId"`
		PendingPlanID      string `json:"pendingPlanId"`
	}
	if err := json.Unmarshal(pw.Body.Bytes(), &pendingResp); err != nil {
		t.Fatal(err)
	}
	if pendingResp.Pending || pendingResp.SubscriptionStatus != "canceling" || pendingResp.PendingPlanID != "FREE" || pendingResp.ExternalID != "sub_resume_cycle" {
		t.Fatalf("unexpected pending response while canceling: %+v", pendingResp)
	}

	// 3. Resume subscription.
	rw := doReq(http.MethodPost, "/api/auth/subscriptions/resume", `{"externalId":"sub_resume_cycle"}`)
	if rw.Code != http.StatusOK || resumeCalls.Load() != 1 {
		t.Fatalf("resume failed: code=%d calls=%d body=%s", rw.Code, resumeCalls.Load(), rw.Body.String())
	}
	lifecycle, err := st.GetSubscriptionLifecycle(ctx, u.ID)
	if err != nil || lifecycle.PendingPlanID != "" || lifecycle.EffectiveAt != nil || lifecycle.OperationID != "" {
		t.Fatalf("lifecycle not cleared after resume: %+v err=%v", lifecycle, err)
	}
	subs, _ := st.ListSubscriptionsByUser(ctx, u.ID)
	if len(subs) != 1 || subs[0].Status != "active" {
		t.Fatalf("expected active subscription after resume, got %+v", subs)
	}

	// 4. Re-cancel the SAME subscription after resuming (must use fresh cycle key and hit Stripe again).
	w2 := doReq(http.MethodPost, "/api/auth/subscriptions/cancel", `{"externalId":"sub_resume_cycle"}`)
	if w2.Code != http.StatusOK || cancelCalls.Load() != 2 {
		t.Fatalf("re-cancel after resume failed: code=%d calls=%d body=%s", w2.Code, cancelCalls.Load(), w2.Body.String())
	}
	subs, _ = st.ListSubscriptionsByUser(ctx, u.ID)
	if len(subs) != 1 || subs[0].Status != "canceling" {
		t.Fatalf("expected canceling after re-cancel, got %+v", subs)
	}
}

func TestSubscriptionCancelHandlesAlreadyCanceledAndMultiEntityFallback(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{Name: "MultiEntity", Email: "multi-cancel@example.invalid", MFAEnabled: true}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	// Subscription has no stripe_profile in meta, actually lives in US Stripe and is already canceled.
	sub := &store.Subscription{
		UserID:     u.ID,
		Provider:   "stripe",
		Kind:       "subscription",
		ExternalID: "sub_us_ended",
		Status:     "active",
		PlanID:     "PRO-MONTHLY-2026",
		Meta:       map[string]any{"customer_id": "cus_us_1"},
	}
	if err := st.UpsertSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}

	hkServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"resource_missing","message":"No such subscription: 'sub_us_ended'"}}`))
	}))
	defer hkServer.Close()

	usServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			t.Error("must not POST cancel_at_period_end to an already-canceled Stripe subscription")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"id":"sub_us_ended","status":"canceled","customer":"cus_us_1","metadata":{"user_id":%q},"cancel_at_period_end":false}`, u.ID)
	}))
	defer usServer.Close()

	h := &handler{store: st}
	h.configureStripeProfiles("hk", map[string]StripeConfig{
		"hk": {Profile: "hk", SecretKey: "sk_test_hk", APIBaseURL: hkServer.URL},
		"us": {Profile: "us", SecretKey: "sk_test_us", APIBaseURL: usServer.URL},
	})

	if err := h.cancelStripeSubscription(ctx, sub); err != nil {
		t.Fatalf("cancel already-canceled US sub should reconcile cleanly, got: %v", err)
	}
	if sub.Status != "cancelled" {
		t.Fatalf("expected cancelled status, got %q", sub.Status)
	}
	if got := subscriptionMetaString(sub.Meta, "stripe_profile"); got != "us" {
		t.Fatalf("expected resolved stripe_profile=us, got %q", got)
	}
	lifecycle, _ := st.GetSubscriptionLifecycle(ctx, u.ID)
	if lifecycle.PendingPlanID != "" || lifecycle.OperationID != "" {
		t.Fatalf("expected clean lifecycle after already-canceled reconciliation, got %+v", lifecycle)
	}

	// Resuming an already-ended subscription returns errSubscriptionAlreadyEnded and keeps lifecycle clean.
	if err := h.resumeStripeSubscription(ctx, sub); err != errSubscriptionAlreadyEnded {
		t.Fatalf("expected errSubscriptionAlreadyEnded, got %v", err)
	}
}

func TestSubscriptionDeletedWebhookClearsPendingCancelForResubscribe(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{Name: "Resub", Email: "resub@example.invalid", MFAEnabled: true}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC().Add(24 * time.Hour)
	sub := &store.Subscription{
		UserID:     u.ID,
		Provider:   "stripe",
		Kind:       "subscription",
		ExternalID: "sub_will_delete",
		Status:     "canceling",
		PlanID:     "PLUS",
		Meta:       map[string]any{"cancelAtPeriodEnd": "true", "expiresAt": end.Format(time.RFC3339)},
	}
	if err := st.UpsertSubscription(ctx, sub); err != nil {
		t.Fatal(err)
	}
	op, err := st.ReserveSubscriptionAction(ctx, u.ID, "subscription-cancel:"+sub.ID, "cancel", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishSubscriptionAction(ctx, u.ID, op.ID, sub.ExternalID, json.RawMessage(`{"outcome":"cancel_scheduled"}`), true, store.BillingPlanFree, &end); err != nil {
		t.Fatal(err)
	}

	h := &handler{store: st}
	h.configureStripeProfiles("hk", map[string]StripeConfig{
		"hk": {Profile: "hk", SecretKey: "sk_test_hk", WebhookSecret: "whsec_test"},
	})
	livemode := false
	event := stripeEvent{
		ID:       "evt_deleted_1",
		Type:     "customer.subscription.deleted",
		Livemode: &livemode,
	}
	event.Data.Object = json.RawMessage(fmt.Sprintf(`{"id":"sub_will_delete","status":"canceled","customer":"cus_1","metadata":{"user_id":%q,"plan_id":"PLUS","kind":"subscription"}}`, u.ID))
	if err := h.handleStripeEvent(ctx, event); err != nil {
		t.Fatalf("handleStripeEvent deleted failed: %v", err)
	}

	lifecycle, err := st.GetSubscriptionLifecycle(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if lifecycle.PendingPlanID != "" || lifecycle.EffectiveAt != nil {
		t.Fatalf("expected PendingPlanID cleared after subscription deleted, got %+v", lifecycle)
	}
	if err := store.CheckSubscriptionAction(*lifecycle, "subscribe", time.Now().UTC()); err != nil {
		t.Fatalf("expected user to be able to re-subscribe after deletion, got %v", err)
	}
}

func TestResumeBlockedWhileRefundReviewPending(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{Name: "RefundBlock", Email: "refund-block@example.invalid", MFAEnabled: true}
	_ = st.CreateUser(ctx, u)
	_ = st.CreateSession(ctx, "tok-rb", u.ID, time.Now().Add(time.Hour))
	end := time.Now().UTC().Add(24 * time.Hour).Unix()
	start := end - 30*24*3600
	sub := &store.Subscription{
		UserID:     u.ID,
		Provider:   "stripe",
		Kind:       "subscription",
		ExternalID: "sub_rb",
		Status:     "canceling",
		PlanID:     "PLUS",
	}
	_ = st.UpsertSubscription(ctx, sub)
	review := &store.FinanceOperation{
		IdempotencyKey: refundReviewKey(u.ID),
		OperationType:  "refund_review",
		TargetType:     "account",
		TargetID:       u.ID,
		Provider:       "stripe",
		Request:        json.RawMessage(`{"accountId":"` + u.ID + `"}`),
	}
	if err := st.CreateSubscriptionRefundReview(ctx, review, 0); err != nil {
		t.Fatal(err)
	}

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"sub_rb","status":"active","customer":"cus_rb","metadata":{"user_id":%q},"cancel_at_period_end":true,"current_period_start":%d,"current_period_end":%d}`, u.ID, start, end)
	}))
	defer provider.Close()

	router := gin.New()
	RegisterRoutes(router, WithStore(st), WithStripeProfiles("hk", map[string]StripeConfig{
		"hk": {
			Profile:    "hk",
			SecretKey:  "sk_test_rb",
			APIBaseURL: provider.URL,
		},
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/auth/subscriptions/resume", bytes.NewBufferString(`{"externalId":"sub_rb"}`))
	req.Header.Set("Authorization", "Bearer tok-rb")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "refund_review_pending") {
		t.Fatalf("expected 409 refund_review_pending, got %d %s", w.Code, w.Body.String())
	}
}
