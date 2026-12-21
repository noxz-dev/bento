CREATE TABLE environments (
	id           TEXT PRIMARY KEY,
	name         TEXT NOT NULL,
	live         INTEGER NOT NULL,
	version      INTEGER NOT NULL,
	created_at   INTEGER NOT NULL,
	destroyed_at INTEGER,
	doc          TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX environments_live_name ON environments (name) WHERE live = 1;

CREATE TABLE revisions (
	env    TEXT NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
	number INTEGER NOT NULL,
	doc    TEXT NOT NULL,
	PRIMARY KEY (env, number)
) STRICT;

-- AUTOINCREMENT keeps a sequence number from being used again after a prune, so
-- a client can resume from any number it has seen.
CREATE TABLE events (
	seq   INTEGER PRIMARY KEY AUTOINCREMENT,
	at    INTEGER NOT NULL,
	env   TEXT NOT NULL,
	type  TEXT NOT NULL,
	actor TEXT NOT NULL,
	doc   TEXT NOT NULL
) STRICT;
CREATE INDEX events_env ON events (env, seq);
CREATE INDEX events_type ON events (type, seq);
CREATE INDEX events_actor ON events (actor, seq);
CREATE INDEX events_at ON events (at);

CREATE TABLE pr_records (
	repo   TEXT NOT NULL,
	number INTEGER NOT NULL,
	doc    TEXT NOT NULL,
	PRIMARY KEY (repo, number)
) STRICT;

CREATE TABLE claimed_commands (
	repo       TEXT NOT NULL,
	number     INTEGER NOT NULL,
	comment_id TEXT NOT NULL,
	PRIMARY KEY (repo, number, comment_id)
) STRICT;

CREATE TABLE images (
	image       TEXT NOT NULL,
	commit_hash TEXT NOT NULL,
	digest      TEXT NOT NULL,
	PRIMARY KEY (image, commit_hash)
) STRICT;

CREATE TABLE builds (
	repo        TEXT NOT NULL,
	commit_hash TEXT NOT NULL,
	ok          INTEGER NOT NULL,
	PRIMARY KEY (repo, commit_hash)
) STRICT;

CREATE TABLE newest_main (
	component   TEXT PRIMARY KEY,
	commit_hash TEXT NOT NULL
) STRICT;

CREATE TABLE git_cache (
	repo        TEXT NOT NULL,
	commit_hash TEXT NOT NULL,
	key         TEXT NOT NULL,
	saved_at    INTEGER NOT NULL,
	value       BLOB NOT NULL,
	PRIMARY KEY (repo, commit_hash, key)
) STRICT;

CREATE TABLE hosts (
	id  TEXT PRIMARY KEY,
	doc TEXT NOT NULL
) STRICT;

CREATE TABLE job_runs (
	id         TEXT PRIMARY KEY,
	env        TEXT NOT NULL,
	started_at INTEGER NOT NULL,
	doc        TEXT NOT NULL
) STRICT;
CREATE INDEX job_runs_env ON job_runs (env, started_at);

CREATE TABLE log_instances (
	id         TEXT PRIMARY KEY,
	env        TEXT NOT NULL,
	component  TEXT NOT NULL,
	started_at INTEGER NOT NULL,
	ended_at   INTEGER,
	doc        TEXT NOT NULL
) STRICT;
CREATE INDEX log_instances_env ON log_instances (env, component, started_at);

CREATE TABLE tokens (
	id         TEXT PRIMARY KEY,
	hash       TEXT NOT NULL UNIQUE,
	expires_at INTEGER,
	doc        TEXT NOT NULL
) STRICT;

CREATE TABLE secrets (
	scope      TEXT NOT NULL,
	name       TEXT NOT NULL,
	ciphertext BLOB NOT NULL,
	meta       BLOB NOT NULL,
	PRIMARY KEY (scope, name)
) STRICT;

CREATE TABLE kv (
	key   TEXT PRIMARY KEY,
	value BLOB NOT NULL
) STRICT;
