package store

import (
	"os"
	"slices"
	"strings"
)

const ReviewGroup = "Review"

// Reserve both sides of the binding. A missing pin, email change or removed
// group must never restore access via free tiers or node email allowances.
func IsReviewTarget(u *User) bool {
	return u != nil && (strings.EqualFold(strings.TrimSpace(u.Email), "review@svc.plus") || (u.ID != "" && u.ID == ReviewAccountID()))
}

func ReviewAccessDisabled(u *User) bool {
	return IsReviewTarget(u) && !HasReviewAccess(u)
}

func HasReviewAccess(u *User) bool {
	return IsReviewIdentity(u) && slices.Contains(u.Groups, ReviewGroup)
}

// Password rotation remains available after the network grant is revoked.
func IsReviewIdentity(u *User) bool {
	return u != nil && u.Active && u.ArchivedAt == nil && u.EmailVerified &&
		strings.EqualFold(strings.TrimSpace(u.Email), "review@svc.plus") &&
		u.ID != "" && u.ID == ReviewAccountID()
}

func ReviewAccountID() string { return strings.TrimSpace(os.Getenv("XCONNECT_REVIEW_ACCOUNT_UUID")) }
