-- From v0.1.0 to v0.2.0. A test compares the result with schema.sql.
DROP TABLE sessions;

ALTER TABLE tokens RENAME TO tokens_old;

CREATE TABLE tokens (
	id         TEXT PRIMARY KEY,
	hash       BLOB NOT NULL UNIQUE,
	old_hash   BLOB UNIQUE,
	version    INTEGER NOT NULL DEFAULT 1,
	label      TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	revoked_at INTEGER,
	run_id     TEXT UNIQUE REFERENCES runs (id)
) STRICT;

-- Tokens that people already have go on working, unless they were dead.
INSERT INTO tokens (id, hash, old_hash, label, created_at, revoked_at, run_id)
	SELECT id, hash, CASE WHEN revoked_at IS NULL AND (used_at IS NOT NULL OR expires_at > ?1) THEN hash END, label, created_at, revoked_at, run_id
	FROM tokens_old;

DROP TABLE tokens_old;

CREATE TABLE sessions (
	hash       BLOB PRIMARY KEY,
	token_id   TEXT NOT NULL REFERENCES tokens (id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
) STRICT;

CREATE TABLE admin_sessions (
	hash       BLOB PRIMARY KEY,
	expires_at INTEGER NOT NULL
) STRICT;

-- People now sign first and confirm their address after that. Whoever was in
-- between signs next and then gets a new link.
UPDATE runs SET email_confirmed_at = NULL WHERE state = 'draft';
DELETE FROM confirmations;
DELETE FROM outbox WHERE kind = 'confirm' AND simulated = 0 AND sent_at IS NULL;

-- The daily limit rises by itself from the first real request on.
INSERT INTO meta (key, value) SELECT 'first_request_at', CAST(min(started_at) AS TEXT) FROM contacts HAVING count(*) > 0;
