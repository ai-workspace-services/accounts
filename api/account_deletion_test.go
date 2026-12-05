package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"account/internal/store"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"
)

const deletionPath = "/api/auth/account/deletion-request"

func deletionCall(router http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestAccountDeletionPasswordAndMFA(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	hash, err := bcrypt.GenerateFromPassword([]byte("current password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	user := &store.User{Name: "paid-customer", Email: "paid@example.test", PasswordHash: string(hash),
		Active: true, Role: store.RoleUser, Level: store.LevelUser, EmailVerified: true, Groups: []string{store.MonthlyPlusQuotaLimitGroup},
		MFAEnabled: true, MFATOTPSecret: "JBSWY3DPEHPK3PXP"}
	other := &store.User{Name: "other", Active: true}
	for _, u := range []*store.User{user, other} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for token, userID := range map[string]string{"active-session": user.ID, "second-session": user.ID, "other-session": other.ID} {
		if err := st.CreateSession(ctx, token, userID, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	router := gin.New()
	RegisterRoutes(router, WithStore(st), WithAccountDeletionRequests(true))

	for _, tc := range []struct {
		method, path, token, body string
		status                    int
	}{
		{http.MethodPost, deletionPath, "", `{"password":"current password"}`, 401},
		{http.MethodDelete, "/api/auth/account", "active-session", "", 403},
		{http.MethodPost, deletionPath, "active-session", `{"password":"incorrect"}`, 401},
		{http.MethodPost, deletionPath, "active-session", `{"password":"current password"}`, 401},
	} {
		rec := deletionCall(router, tc.method, tc.path, tc.token, tc.body)
		if rec.Code != tc.status {
			t.Fatalf("%s %s got %d, want %d: %s", tc.method, tc.path, rec.Code, tc.status, rec.Body)
		}
	}
	mfa, err := totp.GenerateCode(user.MFATOTPSecret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body := `{"password":"current password","mfaCode":"` + mfa + `"}`
	rec := deletionCall(router, http.MethodPost, deletionPath, "active-session", body)
	var receipt struct {
		RequestID   string    `json:"requestId"`
		Status      string    `json:"status"`
		RequestedAt time.Time `json:"requestedAt"`
	}
	if rec.Code != 202 || json.Unmarshal(rec.Body.Bytes(), &receipt) != nil ||
		receipt.RequestID == "" || receipt.Status != "pending" || receipt.RequestedAt.IsZero() {
		t.Fatalf("invalid deletion receipt: %d %s", rec.Code, rec.Body)
	}
	for _, token := range []string{"active-session", "second-session"} {
		if _, _, err := st.GetSession(ctx, token); err != store.ErrSessionNotFound {
			t.Fatalf("target session survived: %v", err)
		}
	}
	if _, _, err := st.GetSession(ctx, "other-session"); err != nil {
		t.Fatalf("other user's session lost: %v", err)
	}
	if err := st.SetUserActiveWithAudit(ctx, user.ID, true, other.ID); err == nil {
		t.Fatal("admin reactivation restored deletion-pending account")
	}
	got, err := st.GetUserByID(ctx, user.ID)
	if err != nil || got.Active || got.Email != user.Email || !slices.Contains(got.Groups, store.MonthlyPlusQuotaLimitGroup) {
		t.Fatalf("account and paid entitlement should remain, with access disabled: %+v %v", got, err)
	}
	if rec := deletionCall(router, http.MethodPost, deletionPath, "active-session", body); rec.Code != 401 {
		t.Fatalf("revoked session replay: %d %s", rec.Code, rec.Body)
	}
}

func TestAccountDeletionOAuthEmailProofBoundToSession(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	user := &store.User{Name: "oauth-customer", Email: "verified@example.test", EmailVerified: true, Active: true, Role: store.RoleUser, Level: store.LevelUser}
	if err := st.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"oauth-session", "another-session"} {
		if err := st.CreateSession(ctx, token, user.ID, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	router := gin.New()
	var sent EmailMessage
	RegisterRoutes(router, WithStore(st), WithAccountDeletionRequests(true), WithEmailSender(EmailSenderFunc(func(_ context.Context, msg EmailMessage) error {
		sent = msg
		return nil
	})))
	rec := deletionCall(router, http.MethodPost, deletionPath+"/email-code", "oauth-session", "")
	if rec.Code != 202 || len(sent.To) != 1 || sent.To[0] != user.Email {
		t.Fatalf("proof issuance: %d %s", rec.Code, rec.Body)
	}
	code := regexp.MustCompile(`[a-f0-9]{64}`).FindString(sent.PlainBody)
	if code == "" || strings.Contains(rec.Body.String(), code) {
		t.Fatal("code must be delivered only by email")
	}
	body := `{"emailCode":"` + code + `"}`
	rec = deletionCall(router, http.MethodPost, deletionPath, "another-session", body)
	if rec.Code != 401 {
		t.Fatalf("cross-session proof accepted: %d %s", rec.Code, rec.Body)
	}
	rec = deletionCall(router, http.MethodPost, deletionPath, "oauth-session", body)
	if rec.Code != 202 {
		t.Fatalf("valid deletion: %d %s", rec.Code, rec.Body)
	}
}

func TestAccountDeletionGateAndBearerOnly(t *testing.T) {
	st := store.NewMemoryStore()
	ctx := context.Background()
	user := &store.User{Name: "free-customer", Active: true, Role: store.RoleUser, Level: store.LevelUser,
		Groups: []string{store.OneTimeTrialQuotaGroup}}
	if err := st.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	const token = "valid-free-session"
	if err := st.CreateSession(ctx, token, user.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	RegisterRoutes(router, WithStore(st))
	for _, path := range []string{deletionPath, deletionPath + "/email-code"} {
		if rec := deletionCall(router, http.MethodPost, path, token, "{}"); rec.Code != 404 {
			t.Fatalf("disabled deletion route %s: %d %s", path, rec.Code, rec.Body)
		}
	}

	enabled := gin.New()
	RegisterRoutes(enabled, WithStore(st), WithAccountDeletionRequests(true))
	req := httptest.NewRequest(http.MethodPost, deletionPath+"?token="+token, strings.NewReader("{}"))
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	enabled.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("ambient cookie or query token authorized deletion: %d %s", rec.Code, rec.Body)
	}
	if rec := deletionCall(router, http.MethodDelete, "/api/auth/account", token, ""); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"recoverable":true`) {
		t.Fatalf("legacy Free cancellation changed: %d %s", rec.Code, rec.Body)
	}
}
