package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"account/internal/routingpolicy"
	"github.com/google/uuid"
)

const AuditActionMonthlyUsageReset = "admin.monthly_usage.reset"

// A minute boundary matches the immutable accounting buckets. Historical buckets
// remain available; quota recomputation starts after the last completed bucket.
func resetUsagePeriod(now time.Time) (time.Time, time.Time) {
	now = now.UTC()
	start := now.Truncate(time.Minute).Add(time.Minute)
	end := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	return start, end
}

// The legacy paused state is shared with operator pauses. Restore access
// only when every configured quota bucket was exhausted before the reset.
func proxyAccessAfterMonthlyReset(state, suspension string, arrears bool, packageName, pricingRule string, included, highSpeed, remaining, remainingHighSpeed int64) string {
	if state == "paused" && suspension != "suspended" && !arrears &&
		!strings.EqualFold(strings.TrimSpace(packageName), "paused") &&
		pricingRule != "plan:"+BillingPlanTrialOnce5GB &&
		(included <= 0 || remaining <= 0) && (highSpeed <= 0 || remainingHighSpeed <= 0) {
		return "active"
	}
	return state
}

func (s *postgresStore) ResetMonthlyUsage(ctx context.Context, id, actor, email, reason string, now time.Time) (*AccountQuotaState, error) {
	start, end := resetUsagePeriod(now)
	if !start.Before(end) {
		return nil, errors.New("retry reset in the next UTC month")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", id); err != nil {
		return nil, err
	}
	var included, highSpeed, remaining, remainingHighSpeed int64
	var currentEmail, proxyState, suspendState, packageName, pricingRule string
	var arrears bool
	if err = tx.QueryRowContext(ctx, `SELECT p.included_quota_bytes,p.high_speed_quota_bytes,q.remaining_included_quota,q.remaining_high_speed_quota,u.email,q.proxy_access_state,q.suspend_state,q.arrears,p.package_name,p.pricing_rule_version FROM account_billing_profiles p JOIN account_quota_states q USING(account_uuid) JOIN users u ON u.uuid::text=q.account_uuid::text WHERE q.account_uuid=$1 FOR UPDATE OF p,q,u`, id).Scan(&included, &highSpeed, &remaining, &remainingHighSpeed, &currentEmail, &proxyState, &suspendState, &arrears, &packageName, &pricingRule); err != nil {
		return nil, err
	}
	if currentEmail != email || (included <= 0 && highSpeed <= 0) {
		return nil, errors.New("account email changed or no monthly quota")
	}
	nextProxyState := proxyAccessAfterMonthlyReset(proxyState, suspendState, arrears, packageName, pricingRule, included, highSpeed, remaining, remainingHighSpeed)
	if _, err = tx.ExecContext(ctx, `UPDATE account_quota_states SET remaining_included_quota=$2,remaining_high_speed_quota=$3,period_start=$4,period_end=$5,effective_at=$6,updated_at=$6,proxy_access_state=$7 WHERE account_uuid=$1`, id, included, highSpeed, start, end, now.UTC(), nextProxyState); err != nil {
		return nil, err
	}
	details, _ := json.Marshal(map[string]any{"target_uuid": id, "email": email, "reason": reason, "before": map[string]any{"remaining_included_quota": remaining, "remaining_high_speed_quota": remainingHighSpeed, "proxy_access_state": proxyState}, "after": map[string]any{"remaining_included_quota": included, "remaining_high_speed_quota": highSpeed, "proxy_access_state": nextProxyState, "period_start": start, "period_end": end}, "expires_at": end})
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_logs(uuid,action,actor_uuid,details,created_at) VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), AuditActionMonthlyUsageReset, actor, details, now.UTC()); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAccountQuotaState(ctx, id)
}

func (s *memoryStore) ResetMonthlyUsage(ctx context.Context, id, actor, email, reason string, now time.Time) (*AccountQuotaState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start, end := resetUsagePeriod(now)
	u, p, q := s.byID[id], s.accountBillingProfiles[id], s.accountQuotaStates[id]
	if !start.Before(end) || u == nil || u.Email != email || p == nil || (p.IncludedQuotaBytes <= 0 && p.HighSpeedQuotaBytes <= 0) || q == nil {
		return nil, errors.New("account email changed or no monthly quota")
	}
	before := q.RemainingIncludedQuota
	beforeHS := q.RemainingHighSpeedQuota
	beforeProxyState := q.ProxyAccessState
	q.ProxyAccessState = proxyAccessAfterMonthlyReset(beforeProxyState, q.SuspendState, q.Arrears, p.PackageName, p.PricingRuleVersion, p.IncludedQuotaBytes, p.HighSpeedQuotaBytes, before, beforeHS)
	q.RemainingIncludedQuota = p.IncludedQuotaBytes
	q.RemainingHighSpeedQuota = p.HighSpeedQuotaBytes
	q.PeriodStart = &start
	q.PeriodEnd = &end
	q.EffectiveAt = now.UTC()
	q.UpdatedAt = now.UTC()
	s.auditLogs = append(s.auditLogs, &AuditLog{UUID: uuid.NewString(), ActorUUID: actor, Action: AuditActionMonthlyUsageReset, CreatedAt: now.UTC(), Details: map[string]any{"target_uuid": id, "email": email, "reason": reason, "before": map[string]any{"remaining_included_quota": before, "remaining_high_speed_quota": beforeHS, "proxy_access_state": beforeProxyState}, "after": map[string]any{"remaining_included_quota": q.RemainingIncludedQuota, "remaining_high_speed_quota": q.RemainingHighSpeedQuota, "proxy_access_state": q.ProxyAccessState, "period_start": start, "period_end": end}, "expires_at": end}})
	return cloneQuotaState(q), nil
}

func (s *memoryStore) expireMonthlyUsageResetLocked(id string, now time.Time) {
	q, p := s.accountQuotaStates[id], s.accountBillingProfiles[id]
	if q == nil || p == nil || q.PeriodEnd == nil || q.PeriodStart == nil || q.PeriodEnd.After(now) {
		return
	}
	matched := false
	for _, a := range s.auditLogs {
		if a.Action != AuditActionMonthlyUsageReset || a.Details["target_uuid"] != id {
			continue
		}
		after, ok := a.Details["after"].(map[string]any)
		if !ok {
			continue
		}
		start, ok1 := after["period_start"].(time.Time)
		end, ok2 := after["period_end"].(time.Time)
		if ok1 && ok2 && start.Equal(*q.PeriodStart) && end.Equal(*q.PeriodEnd) {
			matched = true
			break
		}
	}
	if !matched {
		return
	}
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	var used, hsUsed int64
	for _, b := range s.trafficMinuteBuckets {
		if b.AccountUUID == id && !b.BucketStart.Before(start) && b.BucketStart.Before(end) {
			if strings.TrimSpace(b.RoutingPool) == routingpolicy.RoutingPoolProEC2 {
				hsUsed += max(int64(0), b.TotalBytes)
			} else {
				used += max(int64(0), b.TotalBytes)
			}
		}
	}
	q.RemainingIncludedQuota = max(int64(0), p.IncludedQuotaBytes-used)
	q.RemainingHighSpeedQuota = max(int64(0), p.HighSpeedQuotaBytes-hsUsed)
	q.PeriodStart = &start
	q.PeriodEnd = &end
	q.EffectiveAt = now
	q.UpdatedAt = now
}
