package api

import (
	"account/internal/agentproto"
	"account/internal/agentserver"
	"account/internal/store"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReviewAccess(t *testing.T) {
	u := &store.User{ID: "review-id", Email: "review@svc.plus", Active: true, EmailVerified: true, Groups: []string{store.WhitelistFreeQuotaGroup, "review", "segment:xconnect:review"}}
	setReviewPin(t, u.ID)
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

func TestReviewNodeSelectionAndAuthorization(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{ID: "review", Name: "review", Active: true, EmailVerified: true, Email: "review@svc.plus", ProxyUUID: "11111111-1111-4111-8111-111111111111", Groups: []string{store.ReviewGroup, store.OneTimeTrialQuotaGroup}}
	setReviewPin(t, u.ID)
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	h := handler{store: st}
	now := time.Now().UTC()
	groups := []string{"resource:pro"}
	for _, id := range []string{reviewEntry, "jp.example", ""} {
		clients, _, _, err := h.authorizedAgentClientsWithPolicy(ctx, groups, id)
		if err != nil || (len(clients) == 1) != (id == reviewEntry) {
			t.Fatalf("node %q clients=%d err=%v", id, len(clients), err)
		}
		for _, entry := range []string{reviewEntry, "jp.example"} {
			reader := stubAgentStatusReader{statuses: []agentserver.StatusSnapshot{{
				Agent: agentserver.Identity{ID: "runtime", NodeID: id, Groups: groups}, UpdatedAt: now,
				Report: agentproto.StatusReport{Role: "agent-proxy", Healthy: true, Xray: agentproto.XrayStatus{Running: true, Region: "us", EntryPoint: entry}},
			}}}
			pools := regionalPoolsForUser(reader, networkAccess{Mode: "personal", Allowed: true}, u, "trial", now)
			if (len(pools) == 1) != (id == reviewEntry && entry == reviewEntry) {
				t.Fatalf("node %q entry %q pools=%d", id, entry, len(pools))
			}
		}
	}
}

func TestReviewDisabledOverridesNodeEmailAndFreeAccess(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	u := &store.User{ID: "review", Name: "review", Active: true, EmailVerified: true, Email: "review@svc.plus", ProxyUUID: "11111111-1111-4111-8111-111111111111", Groups: []string{"Beta", "Review", "segment:whitelist:free", "User"}}
	setReviewPin(t, u.ID)
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	h := handler{store: st, agentUsersCacheTTL: time.Hour}
	identity := agentserver.Identity{ID: "runtime", NodeID: reviewEntry, Groups: []string{"resource:pro", unionEmailPrefix + u.Email, "node-email-policy:" + agentproto.PublicEmailUnionPolicy}}
	check := func(want int) {
		t.Helper()
		clients, _, err := h.authorizedAgentClientsForIdentity(ctx, identity, "")
		if err != nil || len(clients) != want {
			t.Fatalf("clients=%d want=%d err=%v", len(clients), want, err)
		}
	}
	check(1)
	t.Setenv("XCONNECT_REVIEW_ACCOUNT_UUID_SHA256", "")
	check(0)
	setReviewPin(t, u.ID)
	u.Groups = []string{"Beta", "segment:whitelist:free", "User"}
	if err := st.UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	check(0)
	if publicUnionEmailMatches(identity.Groups, u) {
		t.Fatal("email bypass")
	}
	identity.Groups = []string{"resource:free"}
	check(0)
	if blocked, err := h.proxyAccountBlocked(ctx, u); err != nil || !blocked {
		t.Fatal("sync allowed")
	}
}

func setReviewPin(t *testing.T, id string) {
	t.Helper()
	t.Setenv("XCONNECT_REVIEW_ACCOUNT_UUID_SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
}

func TestReviewPinStrict(t *testing.T) {
	u := &store.User{ID: "synthetic-id", Email: store.ReviewEmail, Active: true, EmailVerified: true, Groups: []string{"Review"}}
	t.Setenv("XCONNECT_REVIEW_ACCOUNT_UUID", u.ID)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(u.ID)))
	for _, pin := range []string{"", u.ID, strings.ToUpper(digest), digest + "\n", strings.Repeat("z", 64), fmt.Sprintf("%x", sha256.Sum256([]byte(u.ID+"\n")))} {
		t.Setenv("XCONNECT_REVIEW_ACCOUNT_UUID_SHA256", pin)
		if store.IsReviewIdentity(u) || store.HasReviewAccess(u) || !store.ReviewAccessDisabled(u) {
			t.Fatal("invalid pin accepted")
		}
	}
	t.Setenv("XCONNECT_REVIEW_ACCOUNT_UUID_SHA256", digest)
	if !store.HasReviewAccess(u) {
		t.Fatal("valid pin refused")
	}
	u.EmailVerified = false
	if store.IsReviewIdentity(u) || store.HasReviewAccess(u) {
		t.Fatal("unverified identity accepted")
	}
}
