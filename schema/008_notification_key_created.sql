-- ListNotifications reads across a reader's keys newest first: key = ANY(...)
-- ordered by created, then key, then id, all descending. The primary key
-- (key, id) serves the stream's tail of one key, not that read; this index
-- lets each key's newest rows be read in order.

CREATE INDEX notification_key_created_idx
  ON notification (key, created DESC, id DESC);

---- create above / drop below ----

DROP INDEX notification_key_created_idx;
