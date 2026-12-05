package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	AccountDeletionEmailChallenge       = "account_deletion_email"
	AuditActionAccountDeletionRequested = "account.user.deletion_requested"
	deletionPendingState                = "deletion_pending"
)

var (
	ErrAccountDeletionPending = errors.New("account deletion is pending")
	ErrAccountDeletionProof   = errors.New("account deletion proof is invalid or account credentials changed")
)

type AccountDeletionReceipt struct {
	ID          string
	RequestedAt time.Time
}

// AccountDeletionProtected identifies root and shared read-only identities.
func AccountDeletionProtected(user *User) bool {
	if IsRootRole(user.Role) || strings.EqualFold(strings.TrimSpace(user.Role), RoleReadOnly) {
		return true
	}
	for _, group := range user.Groups {
		if strings.EqualFold(strings.TrimSpace(group), "ReadOnly Role") {
			return true
		}
	}
	return false
}

func validateDeletionUser(current, verified *User) error {
	if AccountDeletionProtected(current) {
		return ErrUserProtected
	}
	if !current.Active ||
		current.PasswordHash != verified.PasswordHash ||
		current.MFAEnabled != verified.MFAEnabled ||
		current.MFATOTPSecret != verified.MFATOTPSecret ||
		current.Email != verified.Email ||
		current.EmailVerified != verified.EmailVerified {
		return ErrAccountDeletionProof
	}
	return nil
}

func accountDeletionAudit(userID string, receipt AccountDeletionReceipt) *AuditLog {
	return &AuditLog{
		UUID: uuid.NewString(), Action: AuditActionAccountDeletionRequested, ActorUUID: userID,
		CreatedAt: receipt.RequestedAt,
		Details: map[string]any{
			"target_uuid": userID, "transition_id": receipt.ID, "status": "pending",
		},
	}
}

func (s *memoryStore) RequestAccountDeletion(ctx context.Context, verified *User, sessionToken, emailProof string) (AccountDeletionReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return AccountDeletionReceipt{}, err
	}
	now := time.Now().UTC()
	session := s.sessions[sessionToken]
	if session == nil || session.UserID != verified.ID || !session.ExpiresAt.After(now) {
		return AccountDeletionReceipt{}, ErrSessionNotFound
	}
	if _, pending := s.accountDeletionRequests[verified.ID]; pending {
		return AccountDeletionReceipt{}, ErrAccountDeletionPending
	}
	user := s.byID[verified.ID]
	if user == nil {
		return AccountDeletionReceipt{}, ErrSessionNotFound
	}
	if err := validateDeletionUser(user, verified); err != nil {
		return AccountDeletionReceipt{}, err
	}
	var proof *PasswordRecoveryChallenge
	if user.PasswordHash == "" {
		for _, challenge := range s.passwordRecovery {
			if challenge.UserID == user.ID && challenge.Kind == AccountDeletionEmailChallenge &&
				challenge.Email == user.Email && challenge.ExpiresAt.After(now) &&
				challenge.ConsumedAt.IsZero() && challenge.InvalidatedAt.IsZero() &&
				subtle.ConstantTimeCompare([]byte(challenge.SecretHash), []byte(emailProof)) == 1 {
				proof = challenge
				break
			}
		}
		if proof == nil || !user.EmailVerified {
			return AccountDeletionReceipt{}, ErrAccountDeletionProof
		}
		proof.ConsumedAt = now
	}
	for _, challenge := range s.passwordRecovery {
		if challenge.UserID == user.ID && challenge.ConsumedAt.IsZero() && challenge.InvalidatedAt.IsZero() {
			challenge.InvalidatedAt = now
		}
	}
	for _, code := range s.mfaRecoveryCodes {
		if code.UserID == user.ID && code.ConsumedAt.IsZero() && code.RevokedAt.IsZero() {
			code.RevokedAt = now
		}
	}
	for code, exchange := range s.oauthExchangeCodes {
		if session := s.sessions[exchange.SessionToken]; session != nil && session.UserID == user.ID {
			delete(s.oauthExchangeCodes, code)
		}
	}
	for token, session := range s.sessions {
		if session.UserID == user.ID {
			delete(s.sessions, token)
		}
	}
	user.Active = false
	user.UpdatedAt = now
	receipt := AccountDeletionReceipt{ID: uuid.NewString(), RequestedAt: now}
	s.accountDeletionRequests[user.ID] = receipt
	s.auditLogs = append(s.auditLogs, accountDeletionAudit(user.ID, receipt))
	return receipt, nil
}

func (s *postgresStore) RequestAccountDeletion(ctx context.Context, verified *User, sessionToken, emailProof string) (AccountDeletionReceipt, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountDeletionReceipt{}, err
	}
	defer tx.Rollback()

	var current User
	var state string
	var groups []byte
	err = tx.QueryRowContext(ctx, `
SELECT active, account_lifecycle_state, role, groups, COALESCE(email, ''), email_verified,
       password, mfa_enabled, COALESCE(mfa_totp_secret, '')
FROM public.users WHERE uuid = $1 FOR UPDATE`, verified.ID).Scan(
		&current.Active, &state, &current.Role, &groups, &current.Email, &current.EmailVerified,
		&current.PasswordHash, &current.MFAEnabled, &current.MFATOTPSecret)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountDeletionReceipt{}, ErrSessionNotFound
	}
	if err != nil {
		return AccountDeletionReceipt{}, err
	}
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx, `
SELECT expires_at FROM public.sessions
WHERE user_uuid = $1 AND token = $2 AND expires_at > clock_timestamp()
FOR UPDATE`, verified.ID, sessionToken).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountDeletionReceipt{}, ErrSessionNotFound
	}
	if err != nil {
		return AccountDeletionReceipt{}, err
	}
	if state == deletionPendingState {
		return AccountDeletionReceipt{}, ErrAccountDeletionPending
	}
	if err := json.Unmarshal(groups, &current.Groups); err != nil {
		return AccountDeletionReceipt{}, err
	}
	if err := validateDeletionUser(&current, verified); err != nil {
		return AccountDeletionReceipt{}, err
	}

	now := time.Now().UTC()
	if current.PasswordHash == "" {
		if emailProof == "" || !current.EmailVerified {
			return AccountDeletionReceipt{}, ErrAccountDeletionProof
		}
		var proofID string
		err := tx.QueryRowContext(ctx, `
UPDATE public.password_recovery_challenges SET consumed_at = $4
WHERE user_uuid = $1 AND lower(email_snapshot) = lower($2)
  AND challenge_kind = 'account_deletion_email' AND secret_hash = $3
  AND consumed_at IS NULL AND invalidated_at IS NULL AND expires_at > $4
RETURNING id`, verified.ID, current.Email, emailProof, now).Scan(&proofID)
		if errors.Is(err, sql.ErrNoRows) {
			return AccountDeletionReceipt{}, ErrAccountDeletionProof
		}
		if err != nil {
			return AccountDeletionReceipt{}, err
		}
	}

	receipt := AccountDeletionReceipt{ID: uuid.NewString(), RequestedAt: now}
	audit := accountDeletionAudit(verified.ID, receipt)
	details, err := json.Marshal(audit.Details)
	if err != nil {
		return AccountDeletionReceipt{}, err
	}
	statements := []struct {
		query string
		args  []any
	}{
		{`UPDATE public.users
SET active = false, updated_at = $2, account_lifecycle_state = 'deletion_pending',
    account_lifecycle_changed_at = $2, account_lifecycle_actor_type = 'user',
    account_lifecycle_actor_ref = $1::uuid::text, account_lifecycle_reason = 'self-service deletion requested',
    account_lifecycle_transition_id = $3
WHERE uuid = $1::uuid`, []any{verified.ID, now, receipt.ID}},
		{`INSERT INTO public.account_lifecycle_events
(transition_id, user_uuid, from_state, to_state, actor_type, actor_ref, reason, metadata, occurred_at)
VALUES ($1, $2::uuid, $3, 'deletion_pending', 'user', $2::uuid::text, 'self-service deletion requested', $4, $5)`,
			[]any{receipt.ID, verified.ID, state, details, now}},
		{`INSERT INTO public.audit_logs (uuid, action, actor_uuid, details, created_at)
VALUES ($1, $2, $3, $4, $5)`, []any{audit.UUID, audit.Action, verified.ID, details, now}},
		{`DELETE FROM public.oauth_exchange_codes AS code USING public.sessions AS session
WHERE code.session_token = session.token AND session.user_uuid = $1`, []any{verified.ID}},
		{`DELETE FROM public.sessions WHERE user_uuid = $1`, []any{verified.ID}},
		{`UPDATE public.password_recovery_challenges SET invalidated_at = $2
WHERE user_uuid = $1 AND consumed_at IS NULL AND invalidated_at IS NULL`, []any{verified.ID, now}},
		{`UPDATE public.mfa_recovery_codes SET revoked_at = $2
WHERE user_uuid = $1 AND consumed_at IS NULL AND revoked_at IS NULL`, []any{verified.ID, now}},
		{`UPDATE public.bridge_credentials SET status = 'revoked', token_hash = NULL, token_prefix = '',
    revoked_at = $2, updated_at = $2 WHERE user_uuid = $1 AND status = 'active'`, []any{verified.ID, now}},
	}
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			return AccountDeletionReceipt{}, fmt.Errorf("record deletion and revoke access: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return AccountDeletionReceipt{}, err
	}
	return receipt, nil
}

func isAccountDeletionLock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == "users_deletion_pending_lock"
}
