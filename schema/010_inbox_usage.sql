-- The 'messages' schema usage only ever validated inbox messages, so it is
-- renamed 'inbox'. The rename is in place: every registered schema with the
-- usage keeps it under the new name, and every generation, the active one
-- included, keeps working without being registered again.

ALTER TYPE schema_usage RENAME VALUE 'messages' TO 'inbox';

---- create above / drop below ----

ALTER TYPE schema_usage RENAME VALUE 'inbox' TO 'messages';
