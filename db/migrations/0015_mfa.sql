-- +goose Up
-- Two-factor sign-in (TOTP, RFC 6238) for tenant users, docs/15 §1.
-- The secret itself is sealed (AES-256-GCM, key id inside the value) in core.users.totp_secret;
-- core.user_mfa (0010) holds the state. Enforcement is per role (core.roles.require_mfa) or for the
-- whole tenant (platform.tenants.require_mfa).
--
-- May be applied after later migrations (goose AllowMissing): it only adds columns, which take the
-- table grants already in place, and does not call core.grant_app().

ALTER TABLE core.user_mfa
  ADD COLUMN totp_enabled_at timestamptz,               -- NULL while an enrolment waits for its first code
  ADD COLUMN totp_last_step bigint NOT NULL DEFAULT 0,  -- last accepted 30 s step: a code works once
  ADD COLUMN recovery_codes_created_at timestamptz;

ALTER TABLE core.roles ADD COLUMN require_mfa boolean NOT NULL DEFAULT false;
ALTER TABLE platform.tenants ADD COLUMN require_mfa boolean NOT NULL DEFAULT false;

-- How the session was authenticated ('pwd', 'otp'), carried into every refreshed access token.
ALTER TABLE core.refresh_tokens ADD COLUMN amr text[] NOT NULL DEFAULT '{pwd}';

-- +goose Down
ALTER TABLE core.refresh_tokens DROP COLUMN IF EXISTS amr;
ALTER TABLE platform.tenants DROP COLUMN IF EXISTS require_mfa;
ALTER TABLE core.roles DROP COLUMN IF EXISTS require_mfa;
ALTER TABLE core.user_mfa
  DROP COLUMN IF EXISTS recovery_codes_created_at,
  DROP COLUMN IF EXISTS totp_last_step,
  DROP COLUMN IF EXISTS totp_enabled_at;
