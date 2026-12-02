package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"account/internal/store"
)

func TestAdminDeleteUserArchivesAndAudits(t *testing.T) {
	h := newActiveHarness(t)
	if !h.target.Active {
		t.Fatal("test target should be active before archive")
	}

	req := httptest.NewRequest(http.MethodDelete,
		"/api/auth/admin/users/"+h.target.ID+"?reason=duplicate%20account", nil)
	req.Header.Set("Authorization", "Bearer "+h.adminToken)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	archived, err := h.store.GetUserByID(context.Background(), h.target.ID)
	if err != nil {
		t.Fatalf("archived account must remain addressable: %v", err)
	}
	if archived.Active || archived.ArchivedAt == nil {
		t.Fatalf("expected inactive archived account, got active=%v archivedAt=%v", archived.Active, archived.ArchivedAt)
	}
	if _, err := h.store.GetUserByEmail(context.Background(), h.target.Email); err != nil {
		t.Fatalf("archiving must preserve email identity: %v", err)
	}

	entries, err := h.store.ListAuditLogs(context.Background(), store.AuditLogFilter{
		ActionPrefix: store.AuditActionUserArchive,
		TargetUUID:   h.target.ID,
	})
	if err != nil {
		t.Fatalf("list archive audit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected one archive audit entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.ActorUUID != "admin-1" {
		t.Fatalf("expected admin actor, got %q", entry.ActorUUID)
	}
	if entry.Details["reason"] != "duplicate account" {
		t.Fatalf("expected recorded reason, got %#v", entry.Details["reason"])
	}
}

func TestAdminDeleteUserConcurrentReplayReturnsOneArchive(t *testing.T) {
	h := newActiveHarness(t)
	const requestID = "admin-archive-replay-1"
	type response struct {
		TransitionID string `json:"transitionId"`
	}
	results := make(chan struct {
		status       int
		transitionID string
		body         string
	}, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodDelete,
				"/api/auth/admin/users/"+h.target.ID+"?reason=duplicate%20account", nil)
			req.Header.Set("Authorization", "Bearer "+h.adminToken)
			req.Header.Set("X-Request-ID", requestID)
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, req)
			var payload response
			_ = json.Unmarshal(rec.Body.Bytes(), &payload)
			results <- struct {
				status       int
				transitionID string
				body         string
			}{rec.Code, payload.TransitionID, rec.Body.String()}
		}()
	}
	wg.Wait()
	close(results)
	var transitionID string
	for result := range results {
		if result.status != http.StatusOK {
			t.Fatalf("replayed archive should return 200, got %d: %s", result.status, result.body)
		}
		if result.transitionID == "" {
			t.Fatalf("archive response must include its transition ID: %s", result.body)
		}
		if transitionID == "" {
			transitionID = result.transitionID
		} else if result.transitionID != transitionID {
			t.Fatalf("replay must return the original transition ID, got %q and %q", transitionID, result.transitionID)
		}
	}
	entries, err := h.store.ListAuditLogs(context.Background(), store.AuditLogFilter{
		ActionPrefix: store.AuditActionUserArchive,
		TargetUUID:   h.target.ID,
	})
	if err != nil {
		t.Fatalf("list archive audit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("concurrent replay should write one audit entry, got %d", len(entries))
	}
	changedReq := httptest.NewRequest(http.MethodDelete,
		"/api/auth/admin/users/"+h.target.ID+"?reason=changed%20reason", nil)
	changedReq.Header.Set("Authorization", "Bearer "+h.adminToken)
	changedReq.Header.Set("X-Request-ID", requestID)
	changedRec := httptest.NewRecorder()
	h.router.ServeHTTP(changedRec, changedReq)
	if changedRec.Code != http.StatusConflict {
		t.Fatalf("reusing the request ID with different details should return 409, got %d: %s", changedRec.Code, changedRec.Body.String())
	}
}

func TestAdminDeleteUserRequiresReasonAndProtectsOnlyRoot(t *testing.T) {
	t.Run("reason required", func(t *testing.T) {
		h := newActiveHarness(t)
		req := httptest.NewRequest(http.MethodDelete, "/api/auth/admin/users/"+h.target.ID, nil)
		req.Header.Set("Authorization", "Bearer "+h.adminToken)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
		}
		user, err := h.store.GetUserByID(context.Background(), h.target.ID)
		if err != nil || user.ArchivedAt != nil || !user.Active {
			t.Fatalf("missing reason must leave account unchanged: user=%+v err=%v", user, err)
		}
	})

	t.Run("root protected", func(t *testing.T) {
		h := newActiveHarness(t)
		req := httptest.NewRequest(http.MethodDelete,
			"/api/auth/admin/users/"+h.root.ID+"?reason=retention%20check", nil)
		req.Header.Set("Authorization", "Bearer "+h.adminToken)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
		if got := decodeResponse(t, rec).Error; got != "root_protected" {
			t.Fatalf("expected root_protected, got %q", got)
		}
		stored, err := h.store.GetUserByID(context.Background(), h.root.ID)
		if err != nil || stored.ArchivedAt != nil {
			t.Fatalf("protected root must remain unarchived: user=%+v err=%v", stored, err)
		}
	})

	t.Run("non-root admin can be archived by admin", func(t *testing.T) {
		h := newActiveHarness(t)
		h.target.Role = store.RoleAdmin
		if err := h.store.UpdateUser(context.Background(), h.target); err != nil {
			t.Fatalf("promote target to admin: %v", err)
		}
		req := httptest.NewRequest(http.MethodDelete,
			"/api/auth/admin/users/"+h.target.ID+"?reason=offboard%20admin", nil)
		req.Header.Set("Authorization", "Bearer "+h.adminToken)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 archiving non-root admin, got %d: %s", rec.Code, rec.Body.String())
		}
		stored, err := h.store.GetUserByID(context.Background(), h.target.ID)
		if err != nil || stored.ArchivedAt == nil || stored.Active {
			t.Fatalf("expected non-root admin to be archived: user=%+v err=%v", stored, err)
		}
	})
}

func TestAdminDeleteUserAllowsPaidNonRootAccounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(*testing.T, store.Store, *store.User)
	}{
		{
			name: "active subscription",
			seed: func(t *testing.T, st store.Store, user *store.User) {
				t.Helper()
				if err := st.UpsertSubscription(context.Background(), &store.Subscription{
					UserID: user.ID, Provider: "stripe", Kind: "subscription", ExternalID: "sub-active", Status: "active",
				}); err != nil {
					t.Fatalf("seed paid subscription: %v", err)
				}
			},
		},
		{
			name: "paid quota segment",
			seed: func(t *testing.T, st store.Store, user *store.User) {
				t.Helper()
				user.Groups = []string{store.MonthlyPlusQuotaLimitGroup}
				if err := st.UpdateUser(context.Background(), user); err != nil {
					t.Fatalf("seed paid quota segment: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newActiveHarness(t)
			tc.seed(t, h.store, h.target)
			req := httptest.NewRequest(http.MethodDelete,
				"/api/auth/admin/users/"+h.target.ID+"?reason=paid%20account%20cleanup", nil)
			req.Header.Set("Authorization", "Bearer "+h.adminToken)
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 archiving paid non-root account, got %d: %s", rec.Code, rec.Body.String())
			}
			stored, err := h.store.GetUserByID(context.Background(), h.target.ID)
			if err != nil || stored.ArchivedAt == nil || stored.Active {
				t.Fatalf("paid non-root account must be archived: user=%+v err=%v", stored, err)
			}
		})
	}
}

func TestAdminReactivateArchivedUserRoundTrip(t *testing.T) {
	for _, endpoint := range []string{"activate", "reactivate"} {
		t.Run(endpoint, func(t *testing.T) {
			h := newActiveHarness(t)

			// Archive the target user first.
			delReq := httptest.NewRequest(http.MethodDelete,
				"/api/auth/admin/users/"+h.target.ID+"?reason=archive%20before%20reactivate", nil)
			delReq.Header.Set("Authorization", "Bearer "+h.adminToken)
			delRec := httptest.NewRecorder()
			h.router.ServeHTTP(delRec, delReq)
			if delRec.Code != http.StatusOK {
				t.Fatalf("expected archive 200, got %d: %s", delRec.Code, delRec.Body.String())
			}

			// Reactivate via admin endpoint.
			rec := h.post(t, "/api/auth/admin/users/"+h.target.ID+"/"+endpoint, h.adminToken)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected %s 200 for archived user, got %d: %s", endpoint, rec.Code, rec.Body.String())
			}

			restored, err := h.store.GetUserByID(context.Background(), h.target.ID)
			if err != nil {
				t.Fatalf("reload restored user: %v", err)
			}
			if !restored.Active || restored.ArchivedAt != nil {
				t.Fatalf("expected active non-archived user after %s, got active=%v archivedAt=%v", endpoint, restored.Active, restored.ArchivedAt)
			}

			// Restored user can log in and resolve session.
			userToken := loginFor(t, h.router, h.target.Email, h.password)
			if sessionRec := h.session(t, userToken); sessionRec.Code != http.StatusOK {
				t.Fatalf("expected restored user session 200, got %d: %s", sessionRec.Code, sessionRec.Body.String())
			}

			// Can be archived again afterwards.
			delAgain := httptest.NewRequest(http.MethodDelete,
				"/api/auth/admin/users/"+h.target.ID+"?reason=archive%20again", nil)
			delAgain.Header.Set("Authorization", "Bearer "+h.adminToken)
			delAgainRec := httptest.NewRecorder()
			h.router.ServeHTTP(delAgainRec, delAgain)
			if delAgainRec.Code != http.StatusOK {
				t.Fatalf("expected re-archive 200 after reactivation, got %d: %s", delAgainRec.Code, delAgainRec.Body.String())
			}
		})
	}
}
