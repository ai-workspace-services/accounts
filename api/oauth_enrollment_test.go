package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"account/internal/auth"
	"account/internal/store"

	"github.com/gin-gonic/gin"
)

const mockOAuthBrowserKey = "add4c0deadd4c0deadd4c0deadd4c0deadd4c0deadd4c0deadd4c0deadd4c0de"

func startOAuthCallbackRequest(t *testing.T, router *gin.Engine, provider, code string, params url.Values, browserKey string) *http.Request {
	t.Helper()
	if params == nil {
		params = url.Values{}
	}
	params.Set("frontend_url", "https://console.svc.plus")
	start := httptest.NewRequest(http.MethodGet, "/api/auth/oauth/login/"+provider+"?"+params.Encode(), nil)
	start.Header.Set("X-OAuth-Browser-Key", browserKey)
	opened := httptest.NewRecorder()
	router.ServeHTTP(opened, start)
	if opened.Code != http.StatusTemporaryRedirect {
		t.Fatalf("initiate OAuth: %d %s", opened.Code, opened.Body.String())
	}
	location, err := url.Parse(opened.Header().Get("Location"))
	if err != nil || location.Query().Get("state") == "" {
		t.Fatal("OAuth initiation did not supply state")
	}
	q := url.Values{"code": {code}, "state": {location.Query().Get("state")}}
	callback := httptest.NewRequest(http.MethodGet, "/api/auth/oauth/callback/"+provider+"?"+q.Encode(), nil)
	if browserKey == "" {
		for _, cookie := range opened.Result().Cookies() {
			callback.AddCookie(cookie)
		}
	}
	return callback
}

func postOAuthExchange(t *testing.T, router *gin.Engine, payload map[string]string, browserKey string, want int) map[string]any {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/token/exchange", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-OAuth-Browser-Key", browserKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("OAuth exchange action %q: got %d want %d: %s", payload["action"], rec.Code, want, rec.Body.String())
	}
	var data map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestOAuthFirstEnrollmentRequiresEmailAndPreservesReferral(t *testing.T) {
	for _, provider := range []string{"github", "google"} {
		t.Run(provider, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			t.Setenv("XWORKMATE_SHARED_TENANT_DOMAIN", "console.svc.plus")
			ctx := context.Background()
			st := store.NewMemoryStore()
			inviter := &store.User{Name: "inviter", Email: "inviter@example.com", Active: true}
			if err := st.CreateUser(ctx, inviter); err != nil {
				t.Fatal(err)
			}
			invite, err := st.EnsureReferralCode(ctx, inviter.ID, "REFCODE2026")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			start, end := now.Add(-time.Hour), now.Add(time.Hour)
			if _, err := st.(store.ReferralCampaignStore).ConfigureReferralCampaign(ctx, &store.ReferralCampaign{
				Enabled: true, StartsAt: &start, EndsAt: &end, Reason: "test campaign",
			}); err != nil {
				t.Fatal(err)
			}
			profile := &auth.OAuthUserProfile{ID: "provider-user", Name: "new friend", Email: "friend@example.com", Verified: true}
			mail := &testEmailSender{}
			router := gin.New()
			RegisterRoutes(router, WithStore(st), WithEmailSender(mail), WithEmailVerification(false),
				WithOAuthProviders(map[string]auth.OAuthProvider{provider: &stubOAuthProvider{profile: profile}}))
			req := startOAuthCallbackRequest(t, router, provider, "stub", url.Values{"ref": {invite.Code}, "return_to": {"/referrals"}}, mockOAuthBrowserKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			location, _ := url.Parse(rec.Header().Get("Location"))
			if rec.Code != 307 || location == nil || location.Query().Get("redirect") != "/referrals" {
				t.Fatalf("missing callback or return target: %d %s", rec.Code, rec.Body.String())
			}
			assertNoAccount := func() {
				t.Helper()
				if _, err := st.GetUserByEmail(ctx, profile.Email); !errors.Is(err, store.ErrUserNotFound) {
					t.Fatalf("OAuth callback or bad OTP created an account: %v", err)
				}
			}
			assertNoAccount()
			code := location.Query().Get("exchange_code")
			postOAuthExchange(t, router, map[string]string{"exchange_code": code}, strings.Repeat("f", 64), 401)
			pending := postOAuthExchange(t, router, map[string]string{"exchange_code": code}, mockOAuthBrowserKey, 200)
			postOAuthExchange(t, router, map[string]string{"exchange_code": code}, mockOAuthBrowserKey, 401)
			proof, _ := pending["enrollmentToken"].(string)
			if proof == "" || pending["requiresEmailBinding"] != true || pending["token"] != nil {
				t.Fatal("expected a pending enrollment without a session")
			}
			postOAuthExchange(t, router, map[string]string{"action": "confirm_email", "enrollment_token": proof, "code": "000000"}, "", 400)
			postOAuthExchange(t, router, map[string]string{"action": "send_email", "enrollment_token": proof}, "", 200)
			msg, found := mail.last()
			if !found || len(msg.To) != 1 || msg.To[0] != profile.Email {
				t.Fatal("verification mail was not sent to the provider-verified email")
			}
			otp := extractVerificationCodeFromMessage(t, msg)
			wrong := "000000"
			if otp == wrong {
				wrong = "000001"
			}
			postOAuthExchange(t, router, map[string]string{"action": "confirm_email", "enrollment_token": proof, "code": wrong}, "", 400)
			assertNoAccount()

			confirm := map[string]string{"action": "confirm_email", "enrollment_token": proof, "code": otp}
			session := postOAuthExchange(t, router, confirm, "", 200)
			if session["token"] == nil || session["redirectTo"] != "/referrals" {
				t.Fatal("confirmed enrollment did not create a session and restore destination")
			}
			user, err := st.GetUserByEmail(ctx, profile.Email)
			if err != nil || !user.EmailVerified {
				t.Fatalf("expected verified local account: %v", err)
			}
			referrer, err := st.GetReferralReferrer(ctx, user.ID)
			if err != nil || referrer != inviter.ID {
				t.Fatalf("referral not bound to the new local account: %q %v", referrer, err)
			}
			id, err := st.GetOAuthIdentityUserID(ctx, provider, profile.ID)
			if err != nil || id != user.ID {
				t.Fatalf("OAuth identity not linked: %q %v", id, err)
			}
			postOAuthExchange(t, router, confirm, "", 401)
		})
	}
}

func TestOAuthCallbackRequiresStateFromStart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterRoutes(router, WithStore(store.NewMemoryStore()),
		WithOAuthProviders(map[string]auth.OAuthProvider{"github": &stubOAuthProvider{}}))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/oauth/callback/github?code=stub", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_oauth_state") {
		t.Fatalf("callback without OAuth state: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOAuthProductionBrandReturnOrigins(t *testing.T) {
	h := &handler{store: store.NewMemoryStore()}
	t.Setenv("XWORKMATE_SHARED_TENANT_DOMAIN", "svc.plus")
	for _, origin := range []string{"https://xconnect.svc.plus", "https://xworktech.com"} {
		if h.validateOAuthFrontend(origin) != origin {
			t.Fatalf("approved production Portal origin did not resolve: %s", origin)
		}
	}
	for _, origin := range []string{"http://xconnect.svc.plus", "https://xconnect.svc.plus.external.invalid", "https://xconnect.svc.plus@external.invalid"} {
		if h.validateOAuthFrontend(origin) != "" {
			t.Fatalf("unexpected OAuth origin accepted: %s", origin)
		}
	}
	t.Setenv("XWORKMATE_SHARED_TENANT_DOMAIN", "example.invalid")
	if h.validateOAuthFrontend("https://xconnect.svc.plus") != "" {
		t.Fatal("non-production Accounts must not use the production Portal handoff")
	}
}
