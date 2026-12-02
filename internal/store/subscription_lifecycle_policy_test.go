package store

import (
	"errors"
	"testing"
	"time"
)

func TestSubscriptionLifecycleRollingBoundary(t *testing.T) {
	last := time.Date(2026, 1, 31, 23, 0, 0, 0, time.UTC)
	s := SubscriptionLifecycle{LastChangeAt: &last}
	for _, action := range []string{"upgrade", "downgrade", "renewal"} {
		if !errors.Is(CheckSubscriptionAction(s, action, last.Add(SubscriptionChangeCooldown-time.Nanosecond)), ErrSubscriptionCooldown) {
			t.Fatal(action, "released early")
		}
		if err := CheckSubscriptionAction(s, action, last.Add(SubscriptionChangeCooldown)); err != nil {
			t.Fatal(err)
		}
	}
	for _, action := range []string{"subscribe", "cancel", "refund_execute"} {
		if err := CheckSubscriptionAction(s, action, last); err != nil {
			t.Fatal(action, err)
		}
	}
}

func TestSubscriptionLifecyclePendingAndUnknown(t *testing.T) {
	s := SubscriptionLifecycle{PendingPlanID: "PLUS"}
	for _, action := range []string{"subscribe", "upgrade", "downgrade", "renewal"} {
		if !errors.Is(CheckSubscriptionAction(s, action, time.Now()), ErrSubscriptionChangePending) {
			t.Fatal(action)
		}
	}
	if err := CheckSubscriptionAction(s, "cancel", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := CheckSubscriptionAction(s, "resume", time.Now()); err != nil {
		t.Fatal("resume should be allowed to undo a pending cancellation:", err)
	}
	s.RefundReviewPending = true
	if !errors.Is(CheckSubscriptionAction(s, "resume", time.Now()), ErrSubscriptionChangePending) {
		t.Fatal("resume must be blocked while refund review is pending")
	}
	s.RefundReviewPending = false
	s.OperationID = "unknown-provider-outcome"
	for _, action := range []string{"subscribe", "upgrade", "downgrade", "renewal", "cancel", "resume", "refund_execute"} {
		if !errors.Is(CheckSubscriptionAction(s, action, time.Now()), ErrFinanceOperationInProgress) {
			t.Fatal(action, "bypassed unknown result")
		}
	}
}
