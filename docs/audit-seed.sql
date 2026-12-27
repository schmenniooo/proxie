-- Example caller directory for local audit-mode testing.
-- Ephor owns the production schema. This file is only for the compose
-- Postgres. Apply it with `task seed-audit`. Audit stays off until
-- PROXIE_AUDIT_ENABLED=true is set in .env.proxie.
--
-- The store URL carries the username and password:
--   postgres://proxie:proxie@postgres:5432/proxie?sslmode=disable
--
-- Local keys (plaintext is not stored; only the SHA-256 hash is):
--   audit-dev-key       active caller, organisation org-dev, app app-dev
--   audit-revoked-key   revoked caller, same organisation, app app-revoked

CREATE TABLE IF NOT EXISTS caller_apps (
  organisation_id TEXT NOT NULL,
  caller_app_id TEXT NOT NULL,
  key_hash BYTEA NOT NULL UNIQUE,
  upstream_url TEXT NOT NULL DEFAULT '',
  revoked BOOLEAN NOT NULL DEFAULT false
);

TRUNCATE caller_apps;

INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
VALUES
  (
    'org-dev',
    'app-dev',
    sha256(convert_to('audit-dev-key', 'UTF8')),
    '',
    false
  ),
  (
    'org-dev',
    'app-revoked',
    sha256(convert_to('audit-revoked-key', 'UTF8')),
    '',
    true
  );
