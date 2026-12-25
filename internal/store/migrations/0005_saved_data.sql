-- Copies of databases that environments start from.
CREATE TABLE saved_data (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	doc TEXT NOT NULL
) STRICT;
