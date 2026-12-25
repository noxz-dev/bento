-- Nobody owns an environment any more, so only who created it is kept. The carrier
-- was the one whose quota counted it: its creator, unless somebody took it over.
UPDATE environments
SET doc = json_remove(json_set(doc, '$.creator', json(coalesce(json_extract(doc, '$.carrier'), json_extract(doc, '$.owners[0]')))), '$.owners', '$.carrier')
WHERE json_type(doc, '$.owners') = 'array';
