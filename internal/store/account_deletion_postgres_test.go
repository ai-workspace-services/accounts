package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestAccountDeletionPostgres(t *testing.T) {
	dsn := os.Getenv("ACCOUNT_DELETION_TEST_DSN")
	if dsn == "" {
		t.Skip("requires native Accounts schema in a disposable local PostgreSQL socket fixture")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || len(cfg.Fallbacks) != 0 || !strings.HasPrefix(cfg.Host, "/") || !strings.HasPrefix(cfg.Database, "accounts_deletion_") {
		t.Fatal("refusing to run against a non-fixture database")
	}
	ctx := context.Background()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st := &postgresStore{db: db}

	id, other, credential := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO public.users(uuid,username,email,password,proxy_uuid,email_verified_at)
VALUES($1,$3,$3,'',$5,now()),($2,$4,$4,'fixture-hash',$2,now())`,
		id, other, id+"@example.test", other+"@example.test", uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO public.tenants (id,name,edition,created_at,updated_at)
VALUES($1,'fixture','fixture',now(),now())`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO public.bridge_credentials
(credential_uuid,user_uuid,tenant_id,token_hash,token_prefix)
VALUES($1,$2::uuid,$2::uuid::text,'fixture-bridge-hash','fixture')`, credential, id); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`INSERT INTO public.subscriptions(user_uuid,provider,external_id,status)
VALUES($1::uuid,'stripe',$1::uuid::text,'active')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO public.billing_ledger(id,account_uuid,bucket_start,bucket_end,entry_type,amount_delta)
VALUES($1,$2,now(),now(),'fixture',-2)`, uuid.NewString(), id); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	first, second, otherSession, exchange := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for token, user := range map[string]string{first: id, second: id, otherSession: other} {
		if err := st.CreateSession(ctx, token, user, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateOAuthExchangeCode(ctx, exchange, first, now.Add(time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	user, err := st.GetUserByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	challenge := &PasswordRecoveryChallenge{
		ID: uuid.NewString(), UserID: id, Email: user.Email, Kind: AccountDeletionEmailChallenge,
		SecretHash: "fixture-proof-hash", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}
	if err := st.CreatePasswordRecoveryCodeChallenge(ctx, challenge, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := st.CompletePasswordRecovery(ctx, challenge.ID, "unrelated-password", now); !errors.Is(err, ErrPasswordRecoveryInvalid) {
		t.Fatalf("deletion proof escaped its purpose: %v", err)
	}

	// Force the durable audit write to fail after the user state update.
	if _, err := db.Exec(`CREATE FUNCTION public.reject_fixture_deletion_audit() RETURNS trigger
LANGUAGE plpgsql AS $body$
BEGIN
  IF NEW.action = 'account.user.deletion_requested' THEN
    RAISE EXCEPTION 'fixture audit failure';
  END IF;
  RETURN NEW;
END;
$body$;
CREATE TRIGGER reject_fixture_deletion_audit BEFORE INSERT ON public.audit_logs
FOR EACH ROW EXECUTE FUNCTION public.reject_fixture_deletion_audit();`); err != nil {
		t.Fatal(err)
	}
	removeFault := func() {
		if _, err := db.Exec(`DROP TRIGGER IF EXISTS reject_fixture_deletion_audit ON public.audit_logs;
DROP FUNCTION IF EXISTS public.reject_fixture_deletion_audit();`); err != nil {
			t.Error(err)
		}
	}
	_, failed := st.RequestAccountDeletion(ctx, user, first, challenge.SecretHash)
	removeFault()
	if failed == nil || !strings.Contains(failed.Error(), "fixture audit failure") {
		t.Fatalf("expected audit failure, got %v", failed)
	}
	afterRollback, err := st.GetUserByID(ctx, id)
	if err != nil || !afterRollback.Active {
		t.Fatalf("failed request disabled the account: %+v %v", afterRollback, err)
	}
	if _, _, err := st.GetSession(ctx, first); err != nil {
		t.Fatalf("failed request lost the session: %v", err)
	}

	type outcome struct {
		receipt AccountDeletionReceipt
		err     error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			receipt, err := st.RequestAccountDeletion(ctx, user, first, challenge.SecretHash)
			results <- outcome{receipt, err}
		}()
	}
	var receipt AccountDeletionReceipt
	for range 2 {
		result := <-results
		if errors.Is(result.err, ErrSessionNotFound) {
			continue
		}
		if result.err != nil || receipt.ID != "" {
			t.Fatalf("expected one accepted request: %+v", result)
		}
		receipt = result.receipt
	}
	if receipt.ID == "" || receipt.RequestedAt.IsZero() {
		t.Fatalf("no accepted receipt: %+v", receipt)
	}
	var active bool
	var state, transitionID string
	if err := db.QueryRow(`SELECT active, account_lifecycle_state, account_lifecycle_transition_id
FROM public.users WHERE uuid=$1`, id).Scan(&active, &state, &transitionID); err != nil ||
		active || state != "deletion_pending" || transitionID != receipt.ID {
		t.Fatalf("state %t %s %s: %v", active, state, transitionID, err)
	}
	var lifecycleCount, auditCount int
	if err := db.QueryRow(`SELECT
  (SELECT count(*) FROM public.account_lifecycle_events WHERE user_uuid=$1 AND to_state='deletion_pending'),
  (SELECT count(*) FROM public.audit_logs WHERE actor_uuid=$1 AND action='account.user.deletion_requested')`,
		id).Scan(&lifecycleCount, &auditCount); err != nil || lifecycleCount != 1 || auditCount != 1 {
		t.Fatalf("durable evidence count %d %d: %v", lifecycleCount, auditCount, err)
	}
	for _, token := range []string{first, second} {
		if _, _, err := st.GetSession(ctx, token); !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("target session survived: %v", err)
		}
	}
	if _, _, err := st.GetSession(ctx, otherSession); err != nil {
		t.Fatalf("unrelated session was revoked: %v", err)
	}
	if _, _, found, err := st.ConsumeOAuthExchangeCode(ctx, exchange); err != nil || found {
		t.Fatalf("exchange code survived: %t %v", found, err)
	}
	var bridgeStatus string
	var bridgeHashPresent bool
	if err := db.QueryRow(`SELECT status, token_hash IS NOT NULL FROM public.bridge_credentials
WHERE credential_uuid=$1`, credential).Scan(&bridgeStatus, &bridgeHashPresent); err != nil ||
		bridgeStatus != "revoked" || bridgeHashPresent {
		t.Fatalf("bridge credential survived: %s hashPresent=%t %v", bridgeStatus, bridgeHashPresent, err)
	}
	var subscriptionStatus string
	var retainedAmount float64
	if err := db.QueryRow(`SELECT s.status, l.amount_delta
FROM public.subscriptions s JOIN public.billing_ledger l ON l.account_uuid=s.user_uuid
WHERE s.user_uuid=$1`, id).Scan(&subscriptionStatus, &retainedAmount); err != nil ||
		subscriptionStatus != "active" || retainedAmount != -2 {
		t.Fatalf("billing changed during intake: %s %f %v", subscriptionStatus, retainedAmount, err)
	}
	if err := st.SetUserActiveWithAudit(ctx, id, true, other); !errors.Is(err, ErrAccountDeletionPending) {
		t.Fatalf("admin reactivation bypassed the guard: %v", err)
	}
	if err := st.CreateSession(ctx, uuid.NewString(), id, now.Add(time.Hour)); !isAccountDeletionLock(err) {
		t.Fatalf("session issuance bypassed the guard: %v", err)
	}
	if _, err := db.Exec(`UPDATE public.bridge_credentials SET status='active', revoked_at=NULL
WHERE credential_uuid=$1`, credential); !isAccountDeletionLock(err) {
		t.Fatalf("bridge reactivation bypassed the guard: %v", err)
	}
}
