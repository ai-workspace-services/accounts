BEGIN;

ALTER TABLE public.users DROP CONSTRAINT users_account_lifecycle_state_ck;
ALTER TABLE public.users ADD CONSTRAINT users_account_lifecycle_state_ck
  CHECK (account_lifecycle_state IN ('active', 'archived', 'self_cancelled', 'reactivation_pending', 'deletion_pending'));

ALTER TABLE public.account_lifecycle_events DROP CONSTRAINT account_lifecycle_events_to_state_ck;
ALTER TABLE public.account_lifecycle_events ADD CONSTRAINT account_lifecycle_events_to_state_ck
  CHECK (to_state IN ('active', 'archived', 'self_cancelled', 'reactivation_pending', 'deletion_pending'));

ALTER TABLE public.password_recovery_challenges DROP CONSTRAINT password_recovery_challenges_kind_ck;
ALTER TABLE public.password_recovery_challenges ADD CONSTRAINT password_recovery_challenges_kind_ck
  CHECK (challenge_kind IN ('token', 'code', 'account_deletion_email'));

ALTER TABLE public.users ADD CONSTRAINT users_deletion_pending_inactive_ck
  CHECK (account_lifecycle_state <> 'deletion_pending' OR NOT active);

-- A legacy reactivation request or a stale writer cannot clear deletion
-- intent or enable access while an operator is handling the request.
CREATE FUNCTION public.guard_pending_account_deletion() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  IF OLD.account_lifecycle_state = 'deletion_pending'
      AND (NEW.active OR NEW.account_lifecycle_state <> OLD.account_lifecycle_state) THEN
    RAISE EXCEPTION 'account deletion is pending'
      USING ERRCODE = '23514', CONSTRAINT = 'users_deletion_pending_lock';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER users_deletion_pending_lock
  BEFORE UPDATE OF active, account_lifecycle_state ON public.users
  FOR EACH ROW EXECUTE FUNCTION public.guard_pending_account_deletion();

-- Serialize late login/bridge issuance against the account lock taken at
-- deletion acceptance so an in-flight request cannot recreate access.
CREATE FUNCTION public.guard_pending_account_credentials() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
  lifecycle_state text;
BEGIN
  IF TG_TABLE_NAME = 'bridge_credentials' THEN
    IF NEW.status <> 'active' THEN
      RETURN NEW;
    END IF;
  END IF;

  SELECT u.account_lifecycle_state INTO lifecycle_state
  FROM public.users u WHERE u.uuid = NEW.user_uuid FOR KEY SHARE;
  IF lifecycle_state = 'deletion_pending' THEN
    RAISE EXCEPTION 'account deletion is pending'
      USING ERRCODE = '23514', CONSTRAINT = 'users_deletion_pending_lock';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER sessions_deletion_pending_lock
  BEFORE INSERT OR UPDATE OF user_uuid ON public.sessions
  FOR EACH ROW EXECUTE FUNCTION public.guard_pending_account_credentials();

CREATE TRIGGER bridge_credentials_deletion_pending_lock
  BEFORE INSERT OR UPDATE OF user_uuid, status, token_hash ON public.bridge_credentials
  FOR EACH ROW EXECUTE FUNCTION public.guard_pending_account_credentials();

COMMIT;
