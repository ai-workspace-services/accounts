package api

import (
	"account/internal/store"
	"testing"
)

func TestReviewAccess(t *testing.T) {
	u := &store.User{ID: "review-id", Email: "review@svc.plus", Active: true, EmailVerified: true, Groups: []string{store.WhitelistFreeQuotaGroup}}
	t.Setenv("XCONNECT_REVIEW_ACCOUNT_UUID", u.ID)
	if store.HasReviewAccess(u) {
		t.Fatal("missing group")
	}
	u.Groups = append(u.Groups, store.ReviewGroup)
	q := &store.AccountQuotaState{AccountUUID: u.ID, ProxyAccessState: "paused", QuotaExhaustedPause: true}
	if !reviewQuotaPause(u, q) || store.IsMonthlyQuotaLimitMember(u) || effectiveAgentResourceClass(networkAccess{}, u, "free") != agentResourcePro {
		t.Fatal("review grant missing")
	}
	q.OperatorPaused = true
	if reviewQuotaPause(u, q) {
		t.Fatal("operator pause bypassed")
	}
	u.ID = "replacement"
	if store.HasReviewAccess(u) || !store.IsMonthlyQuotaLimitMember(u) {
		t.Fatal("grant transferred")
	}
}
