-- Additive recovery columns on lend_grants and a token-independent
-- lend_pending journal for crash-atomic reconciliation with reports.db.
ALTER TABLE lend_grants ADD COLUMN device_id TEXT NOT NULL DEFAULT '';
ALTER TABLE lend_grants ADD COLUMN device_key TEXT NOT NULL DEFAULT '';
ALTER TABLE lend_grants ADD COLUMN committed INTEGER NOT NULL DEFAULT 0;

CREATE TABLE lend_pending (
  device_id  TEXT PRIMARY KEY,
  token_hash TEXT NOT NULL,
  device_key TEXT NOT NULL,
  machine_id TEXT NOT NULL,
  account_id INTEGER NOT NULL
);
