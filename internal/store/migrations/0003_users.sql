-- People who may sign in. The password is a hash and stays out of the document.
CREATE TABLE users (
	id TEXT PRIMARY KEY,
	password TEXT NOT NULL DEFAULT '',
	last_seen INTEGER NOT NULL DEFAULT 0,
	doc TEXT NOT NULL
) STRICT;
