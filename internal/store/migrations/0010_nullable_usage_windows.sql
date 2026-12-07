-- 0010_nullable_usage_windows: let a usage window be absent.
--
-- Some accounts have no 5-hour limit (Claude Code /usage shows only weekly
-- bars) and /api/oauth/usage omits five_hour. The pct columns were NOT NULL
-- DEFAULT 0, so an absent window was stored as a real 0% and rendered as
-- "5h 0%". NULL now means "window not reported". SQLite cannot drop NOT NULL
-- in place, so both tables are rebuilt. Existing 0 values are kept as-is: a
-- genuine idle 0% is indistinguishable from the old absent case, and the next
-- poll rewrites oauth_usage with the truth.

CREATE TABLE oauth_usage_new (
  account_id            INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
  five_hour_pct         REAL,
  five_hour_reset_at    INTEGER,
  seven_day_pct         REAL,
  seven_day_reset_at    INTEGER,
  source                TEXT    NOT NULL DEFAULT 'oauth',
  fetched_at            INTEGER NOT NULL
);
INSERT INTO oauth_usage_new SELECT account_id, five_hour_pct, five_hour_reset_at,
  seven_day_pct, seven_day_reset_at, source, fetched_at FROM oauth_usage;
DROP TABLE oauth_usage;
ALTER TABLE oauth_usage_new RENAME TO oauth_usage;

CREATE TABLE usage_history_new (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id    INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  ts            INTEGER NOT NULL,
  five_hour_pct REAL,
  seven_day_pct REAL
);
INSERT INTO usage_history_new SELECT id, account_id, ts, five_hour_pct, seven_day_pct FROM usage_history;
DROP TABLE usage_history;
ALTER TABLE usage_history_new RENAME TO usage_history;
CREATE INDEX idx_usage_history_acct_ts ON usage_history(account_id, ts);
