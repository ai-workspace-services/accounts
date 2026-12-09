package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

func (s *postgresStore) SetProxyAccessWithAudit(ctx context.Context, id, state string, audit *AuditLog) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", id); err != nil {
		return err
	}
	before := "active"
	err = tx.QueryRowContext(ctx, "SELECT proxy_access_state FROM account_quota_states WHERE account_uuid=$1 FOR UPDATE", id).Scan(&before)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if before == state && state == "active" {
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO account_quota_states(account_uuid, proxy_access_state, effective_at, remaining_included_quota, remaining_high_speed_quota)
		SELECT $1,$2,now(),COALESCE(p.included_quota_bytes,0),COALESCE(p.high_speed_quota_bytes,0)
		FROM (SELECT 1) seed LEFT JOIN account_billing_profiles p ON p.account_uuid=$1
		ON CONFLICT (account_uuid)
		DO UPDATE SET proxy_access_state=EXCLUDED.proxy_access_state,updated_at=now()`, id, state); err != nil {
		return err
	}
	audit.Details["before"] = map[string]string{"proxy_access_state": before}
	if err := insertAuditLog(ctx, tx, audit); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *memoryStore) SetProxyAccessWithAudit(ctx context.Context, id, state string, audit *AuditLog) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	quota := s.accountQuotaStates[id]
	if quota == nil && state == "active" {
		return nil
	}
	if quota == nil {
		quota = &AccountQuotaState{AccountUUID: id, SuspendState: "active", ProxyAccessState: "active", ThrottleState: "normal", EffectiveAt: now}
		if profile := s.accountBillingProfiles[id]; profile != nil {
			quota.RemainingIncludedQuota = profile.IncludedQuotaBytes
			quota.RemainingHighSpeedQuota = profile.HighSpeedQuotaBytes
		}
		s.accountQuotaStates[id] = quota
	}
	if quota.ProxyAccessState == state && state == "active" {
		return nil
	}
	audit.Details["before"] = map[string]string{"proxy_access_state": quota.ProxyAccessState}
	quota.ProxyAccessState = state
	quota.UpdatedAt = now
	audit.UUID = uuid.NewString()
	audit.CreatedAt = now
	s.auditLogs = append(s.auditLogs, cloneAuditLog(audit))
	return nil
}
