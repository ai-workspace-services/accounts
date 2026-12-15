package store

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"
)

const ReviewEmail = "review@svc.plus"
const ReviewGroup = "Review"

// Reserve both sides of the binding. A missing pin, email change or removed
// group must never restore access via free tiers or node email allowances.
func IsReviewTarget(u *User) bool {
	return u != nil && (strings.EqualFold(strings.TrimSpace(u.Email), ReviewEmail) || (matchesReviewPin(u.ID)))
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
		strings.EqualFold(strings.TrimSpace(u.Email), ReviewEmail) &&
		matchesReviewPin(u.ID)
}

func matchesReviewPin(id string) bool {
	pin := os.Getenv("XCONNECT_REVIEW_ACCOUNT_UUID_SHA256")
	if id == "" || len(pin) != sha256.Size*2 {
		return false
	}
	digest := sha256.Sum256([]byte(id))
	return pin == hex.EncodeToString(digest[:])
}
