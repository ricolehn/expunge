-- Times are Unix milliseconds. NULL means "not yet".

CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
) STRICT;

-- One person's run. After the deletion only id, tag, dry_run, state and
-- deleted_at are left; the tag is random and lets late replies be recognised
-- and deleted.
CREATE TABLE runs (
	id                 TEXT PRIMARY KEY,
	tag                TEXT NOT NULL UNIQUE,
	state              TEXT NOT NULL CHECK (state IN ('draft','queued','sending','waiting','complete','cancelled','deleted')),
	dry_run            INTEGER NOT NULL,
	created_at         INTEGER,
	active_at          INTEGER,                     -- last change by the person
	details            TEXT NOT NULL DEFAULT '',    -- JSON
	email              TEXT NOT NULL DEFAULT '',    -- lower case, for comparing
	submitted_at       INTEGER,
	email_confirmed_at INTEGER,
	us                 INTEGER NOT NULL DEFAULT 0,
	us_chosen_at       INTEGER,
	signed_at          INTEGER,
	signed_name        TEXT NOT NULL DEFAULT '',
	authorization_text TEXT NOT NULL DEFAULT '',
	queued_at          INTEGER,
	started_at         INTEGER,
	sent_at            INTEGER,                     -- the last request
	finished_at        INTEGER,                     -- complete or cancelled
	unread             INTEGER NOT NULL DEFAULT 0,  -- new mail for Delistd to read
	read_at            INTEGER,                     -- when Delistd last read it
	purge              TEXT NOT NULL DEFAULT '',    -- what to look for in the mailbox while a deletion runs
	deleted_at         INTEGER,
	-- Nobody gets past the draft without a confirmed address and a signature.
	CHECK (state NOT IN ('queued','sending','waiting','complete')
	       OR (email_confirmed_at IS NOT NULL AND signed_at IS NOT NULL AND signed_name <> '' AND authorization_text <> ''))
) STRICT;

CREATE INDEX runs_state ON runs (state);
CREATE INDEX runs_email ON runs (email);

-- A person's personal link. Its secret isn't stored: it is computed from the id,
-- the version and EXPUNGE_SECRET, so that the link can be shown again.
CREATE TABLE tokens (
	id         TEXT PRIMARY KEY,
	hash       BLOB NOT NULL UNIQUE,        -- of the link's secret
	old_hash   BLOB UNIQUE,                 -- of the token v0.1.0 made; it works until there is a new link
	version    INTEGER NOT NULL DEFAULT 1,  -- a new link raises it
	label      TEXT NOT NULL,               -- whom the admin made it for, empty once everything is deleted
	created_at INTEGER NOT NULL,
	revoked_at INTEGER,
	run_id     TEXT UNIQUE REFERENCES runs (id)
) STRICT;

CREATE TABLE sessions (
	hash       BLOB PRIMARY KEY,
	token_id   TEXT NOT NULL REFERENCES tokens (id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
) STRICT;

CREATE TABLE admin_sessions (
	hash       BLOB PRIMARY KEY,
	expires_at INTEGER NOT NULL
) STRICT;

CREATE TABLE confirmations (
	hash       BLOB PRIMARY KEY,
	run_id     TEXT NOT NULL REFERENCES runs (id),
	email      TEXT NOT NULL,
	expires_at INTEGER NOT NULL
) STRICT;

-- The brokers of a run, fixed when it starts. The primary key is why nobody is
-- contacted twice.
CREATE TABLE requests (
	run_id      TEXT NOT NULL REFERENCES runs (id),
	broker_id   TEXT NOT NULL,
	position    INTEGER NOT NULL,
	name        TEXT NOT NULL,
	website     TEXT NOT NULL,
	opt_out_url TEXT NOT NULL,
	domains     TEXT NOT NULL,                     -- where answers come from, space separated
	us          INTEGER NOT NULL,
	state       TEXT NOT NULL DEFAULT 'planned' CHECK (state IN ('planned','sending','sent','unconfirmed','failed')),
	tries       INTEGER NOT NULL DEFAULT 0,
	records     INTEGER NOT NULL DEFAULT 0,        -- attempts Delistd has on record; one more after a crash means the email's fate is known
	retry_at    INTEGER,
	started_at  INTEGER,
	finished_at INTEGER,
	message_id  TEXT NOT NULL DEFAULT '',
	result      TEXT NOT NULL DEFAULT '',          -- group in the summary
	result_url  TEXT NOT NULL DEFAULT '',          -- where the person can go on alone
	link_url    TEXT NOT NULL DEFAULT '',          -- newest confirmation link
	link_state  TEXT NOT NULL DEFAULT '' CHECK (link_state IN ('','new','accepted','failed')),
	link_tries  INTEGER NOT NULL DEFAULT 0,
	link_at     INTEGER,
	PRIMARY KEY (run_id, broker_id)
) STRICT;

-- The last line of defence before a broker is contacted, whatever the code
-- above it does.
CREATE TRIGGER requests_need_consent BEFORE UPDATE OF state ON requests WHEN NEW.state = 'sending'
BEGIN
	SELECT RAISE(ABORT, 'the run is not sending, or its address or signature is missing')
	WHERE NOT EXISTS (SELECT 1 FROM runs WHERE id = NEW.run_id AND state = 'sending' AND dry_run = 0
	                  AND email_confirmed_at IS NOT NULL AND signed_at IS NOT NULL);
	SELECT RAISE(ABORT, 'the person did not choose US companies')
	WHERE NEW.us = 1 AND NOT EXISTS (SELECT 1 FROM runs WHERE id = NEW.run_id AND us = 1);
	SELECT RAISE(ABORT, 'this broker was already contacted')
	WHERE OLD.state <> 'planned';
END;

-- Every broker email, for the limits. It outlives the run without saying whose
-- it was: run_id is cleared when the run is deleted. The hash keeps the limit
-- per person even if somebody deletes everything and starts again at once.
CREATE TABLE contacts (
	id          INTEGER PRIMARY KEY,
	run_id      TEXT REFERENCES runs (id),
	person      BLOB,            -- keyed hash of the address, cleared after a day
	broker_id   TEXT NOT NULL,
	started_at  INTEGER NOT NULL,
	finished_at INTEGER,
	delivered   INTEGER          -- 0: certainly not sent
) STRICT;

CREATE INDEX contacts_finished ON contacts (finished_at);
CREATE INDEX contacts_run ON contacts (run_id);

-- Emails to users and to the admin.
CREATE TABLE outbox (
	id         INTEGER PRIMARY KEY,
	run_id     TEXT REFERENCES runs (id),
	kind       TEXT NOT NULL,
	recipient  TEXT NOT NULL,
	subject    TEXT NOT NULL,
	text       TEXT NOT NULL,
	html       TEXT NOT NULL,
	simulated  INTEGER NOT NULL, -- dry run: only shown, never sent
	created_at INTEGER NOT NULL,
	next_at    INTEGER,          -- NULL: nothing left to do
	tries      INTEGER NOT NULL DEFAULT 0,
	sent_at    INTEGER
) STRICT;

CREATE UNIQUE INDEX outbox_once ON outbox (run_id, kind) WHERE kind IN ('queued','started','summary');
CREATE INDEX outbox_due ON outbox (next_at) WHERE next_at IS NOT NULL;

-- How far each mailbox folder has been sorted.
CREATE TABLE folders (
	name     TEXT PRIMARY KEY,
	validity INTEGER NOT NULL,
	last_uid INTEGER NOT NULL
) STRICT;

-- What stays of a complete run: numbers without a person or a day.
CREATE TABLE totals (
	id            INTEGER PRIMARY KEY,
	year          INTEGER NOT NULL,
	contacted     INTEGER NOT NULL,
	deleted       INTEGER NOT NULL,
	no_data       INTEGER NOT NULL,
	rejected      INTEGER NOT NULL,
	no_response   INTEGER NOT NULL,
	skipped       INTEGER NOT NULL,
	open          INTEGER NOT NULL,
	not_delivered INTEGER NOT NULL,
	CHECK (contacted = deleted + no_data + rejected + no_response + skipped + open + not_delivered)
) STRICT;
