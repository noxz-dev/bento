-- Host tokens used to last forever unless the runner renewed them. These get as
-- long as a new one, which leaves a host time to renew or to join again.
UPDATE tokens
SET expires_at = unixepoch('now', '+90 days') * 1000000,
	doc = json_set(doc, '$.expires_at', strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+90 days'))
WHERE expires_at IS NULL AND json_extract(doc, '$.purpose') = 'runner';
