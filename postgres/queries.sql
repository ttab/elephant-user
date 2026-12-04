-- name: ListInboxMessages :many
SELECT m.id, m.uuid, m.recipient, m.created, m.created_by, m.payload,
       COALESCE(s.is_read, false)::bool AS is_read
FROM inbox_message AS m
     LEFT JOIN inbox_message_state AS s
       ON s.message_id = m.id AND s.subject = @subject
WHERE m.recipient = ANY(@owners::text[])
      AND (@before_id::bigint = 0 OR m.id < @before_id)
      AND NOT COALESCE(s.hidden, false)
ORDER BY m.id DESC
LIMIT sqlc.arg('limit')::bigint;

-- name: GetInboxMessageForReader :one
SELECT m.id, m.uuid, m.recipient, m.created, m.created_by, m.payload,
       COALESCE(s.is_read, false)::bool AS is_read
FROM inbox_message AS m
     LEFT JOIN inbox_message_state AS s
       ON s.message_id = m.id AND s.subject = @subject
WHERE m.id = @id
      AND m.recipient = ANY(@owners::text[])
      AND NOT COALESCE(s.hidden, false);

-- name: GetInboxMessageUUIDAndHiddenForReader :one
SELECT m.uuid, COALESCE(s.hidden, false)::bool AS hidden
FROM inbox_message AS m
     LEFT JOIN inbox_message_state AS s
       ON s.message_id = m.id AND s.subject = @subject
WHERE m.id = @id
      AND m.recipient = ANY(@owners::text[]);

-- name: GetInboxMessageForRecipient :one
SELECT id, (payload = @payload::jsonb)::bool AS same_payload
FROM inbox_message
WHERE recipient = @recipient
      AND uuid = @uuid;

-- name: InsertInboxMessage :exec
INSERT INTO inbox_message(
      id, uuid, recipient, created, created_by, payload
) VALUES (
      @id, @uuid, @recipient, @created, @created_by, @payload
);

-- name: SetInboxReadState :one
-- Returns the message id only when the state changed. Unread is what a
-- message without a state row already is, so that inserts nothing, and a
-- message the subject hid takes no read state.
INSERT INTO inbox_message_state (message_id, subject, is_read, hidden, updated)
SELECT @message_id::bigint, @subject::text, @is_read::bool, false,
       @updated::timestamptz
WHERE @is_read::bool
      OR EXISTS (
         SELECT 1 FROM inbox_message_state AS s
         WHERE s.message_id = @message_id::bigint
               AND s.subject = @subject::text
      )
ON CONFLICT (message_id, subject) DO UPDATE
SET is_read = EXCLUDED.is_read,
    updated = EXCLUDED.updated
WHERE inbox_message_state.is_read <> EXCLUDED.is_read
      AND NOT inbox_message_state.hidden
RETURNING message_id;

-- name: HideInboxMessage :one
-- Returns the message id only when the message was not hidden yet.
INSERT INTO inbox_message_state (message_id, subject, is_read, hidden, updated)
VALUES (@message_id, @subject, false, true, @updated)
ON CONFLICT (message_id, subject) DO UPDATE
SET hidden = true,
    updated = EXCLUDED.updated
WHERE NOT inbox_message_state.hidden
RETURNING message_id;

-- name: GetLatestMessageId :one
SELECT COALESCE(MAX(id), 0)::bigint AS latest_id
FROM message
WHERE recipient = @recipient;

-- name: ListMessagesAfterId :many
SELECT recipient, id, type, created, created_by, doc_uuid, doc_type, payload
FROM message
WHERE recipient = @recipient
      AND id > @after_id
ORDER BY id ASC
LIMIT sqlc.arg('limit')::bigint;

-- name: NextMessageID :one
INSERT INTO message_write_lock(
      recipient, message_type, current_message_id
) VALUES (
      @recipient, @message_type, 1
)
ON CONFLICT(recipient, message_type)
DO UPDATE SET
  current_message_id = message_write_lock.current_message_id + 1
RETURNING current_message_id;

-- name: ReserveSequenceValues :one
UPDATE sequence_counter
SET value = value + @count::bigint
WHERE name = @name
RETURNING value;

-- name: InsertMessage :exec
INSERT INTO message(
      recipient, id, type, created, created_by, doc_uuid, doc_type, payload
) VALUES (
      @recipient, @id, @type, @created, @created_by, @doc_uuid, @doc_type, @payload
);

-- name: UpsertUser :exec
INSERT INTO "user"(
      sub, created, kind
) VALUES (
      @sub, @created, @kind
)
ON CONFLICT (sub)
DO NOTHING;

-- name: Notify :exec
SELECT pg_notify(@channel::text, @message::text);

-- name: DeleteOldInboxMessages :exec
DELETE FROM inbox_message
WHERE created < now() - INTERVAL '6 months';

-- name: DeleteOldMessages :exec
DELETE FROM message
WHERE created < now() - INTERVAL '2 weeks';

-- name: GetProperties :many
SELECT owner, application, key, value, created, updated
FROM property
WHERE owner = @owner
      AND (sqlc.narg('application')::text IS NULL OR application = sqlc.narg('application')::text)
      AND (sqlc.slice('keys')::text[] IS NULL OR key = ANY(sqlc.slice('keys')::text[]));

-- name: UpsertProperty :exec
INSERT INTO property (
      owner, application, key, value, updated
) VALUES (
      @owner, @application, @key, @value, now()
)
ON CONFLICT (owner, application, key)
DO UPDATE SET
  value = EXCLUDED.value,
  updated = now();

-- name: DeleteProperty :one
DELETE FROM property
WHERE owner = @owner
      AND application = @application
      AND key = @key
RETURNING 1;

-- name: GetDocument :one
SELECT owner, application, type, key, version, schema_version,
       title, created, updated, updated_by, payload
FROM document
WHERE owner = @owner
      AND application = @application
      AND type = @type
      AND key = @key;

-- name: ListDocumentsMetadata :many
SELECT owner, application, type, key, version, schema_version,
       title, created, updated, updated_by
FROM document
WHERE owner = ANY(@owners::text[])
      AND (sqlc.narg('application')::text IS NULL OR application = sqlc.narg('application')::text)
      AND (sqlc.narg('type')::text IS NULL OR type = sqlc.narg('type')::text)
ORDER BY application ASC, type ASC, key ASC;

-- name: ListDocumentsFull :many
SELECT owner, application, type, key, version, schema_version,
       title, created, updated, updated_by, payload
FROM document
WHERE owner = ANY(@owners::text[])
      AND (sqlc.narg('application')::text IS NULL OR application = sqlc.narg('application')::text)
      AND (sqlc.narg('type')::text IS NULL OR type = sqlc.narg('type')::text)
ORDER BY application ASC, type ASC, key ASC;

-- name: UpsertDocument :one
INSERT INTO document (
      owner, application, type, key,
      version, schema_version, title, created,
      updated, updated_by, payload
) VALUES (
      @owner, @application, @type, @key,
      1, @schema_version, @title, now(),
      now(), @updated_by, @payload
)
ON CONFLICT (owner, application, type, key)
DO UPDATE SET
  version = document.version + 1,
  schema_version = EXCLUDED.schema_version,
  title = EXCLUDED.title,
  updated_by = EXCLUDED.updated_by,
  updated = now(),
  payload = EXCLUDED.payload
RETURNING version;

-- name: DeleteDocument :one
DELETE FROM document
WHERE owner = @owner
      AND application = @application
      AND type = @type
      AND key = @key
RETURNING 1;

-- name: GetLatestEventLogId :one
SELECT COALESCE(MAX(id), 0)::bigint
FROM eventlog
WHERE owner = ANY(@owners::text[]);

-- name: InsertEventLog :exec
INSERT INTO eventlog (
      id, owner, type, resource_kind, application, document_type,
      key, version, updated_by, created, payload
) VALUES (
      @id,
      @owner,
      @type, -- type (update/delete)
      @resource_kind, -- resource_kind (document/property)
      @application,
      @document_type, -- empty if resource_kind is 'property'
      @key,
      @version,
      @updated_by,
      @created,
      @payload
);

-- name: GetEventLogEntriesAfterId :many
SELECT id, owner, type, resource_kind, application, document_type,
       key, version, updated_by, created, payload
FROM eventlog
WHERE owner = ANY(@owners::text[])
      AND id > @after_id
ORDER BY id ASC
LIMIT sqlc.arg('limit')::bigint;

-- name: EnsureSchema :exec
INSERT INTO document_schema (name, version, spec, usage)
VALUES (@name, @version, @spec, @usage)
ON CONFLICT (name, version) DO NOTHING;

-- name: GetSchema :one
SELECT name, version, spec, usage
FROM document_schema
WHERE name = @name AND version = @version;

-- name: GetActiveSchema :one
SELECT ds.name, ds.version, ds.spec, ds.usage
FROM config_generation AS cg
     INNER JOIN config_generation_schema AS cgs
           ON cgs.generation_id = cg.id
     INNER JOIN document_schema AS ds
           ON ds.name = cgs.name AND ds.version = cgs.version
WHERE cg.active AND cgs.name = @name;

-- name: InsertConfigGeneration :one
INSERT INTO config_generation (identity_hash, description)
VALUES (@identity_hash, @description)
RETURNING id, identity_hash, description, created_at, activated_at, active;

-- name: GetConfigGenerationByIdentityHash :one
SELECT id, identity_hash, description, created_at, activated_at, active
FROM config_generation
WHERE identity_hash = @identity_hash;

-- name: InsertConfigGenerationSchema :exec
INSERT INTO config_generation_schema (generation_id, name, version, ordinal)
VALUES (@generation_id, @name, @version, @ordinal);

-- name: DeactivateActiveConfigGeneration :exec
UPDATE config_generation SET active = false
WHERE active AND id != @exclude_id;

-- name: ActivateConfigGeneration :exec
UPDATE config_generation SET active = true, activated_at = now()
WHERE id = @id;

-- name: GetActiveConfigGeneration :one
SELECT id, identity_hash, description, created_at, activated_at, active
FROM config_generation
WHERE active;

-- name: GetConfigGeneration :one
SELECT id, identity_hash, description, created_at, activated_at, active
FROM config_generation
WHERE id = @id;

-- name: ListConfigGenerations :many
SELECT id, identity_hash, description, created_at, activated_at, active
FROM config_generation
WHERE (sqlc.arg(before)::bigint = 0 OR id < sqlc.arg(before)::bigint)
ORDER BY id DESC
LIMIT sqlc.arg(page_size)::bigint;

-- name: GetConfigGenerationSchemas :many
SELECT cgs.name, cgs.version, ds.usage
FROM config_generation_schema AS cgs
     INNER JOIN document_schema AS ds
           ON ds.name = cgs.name AND ds.version = cgs.version
WHERE cgs.generation_id = @generation_id
ORDER BY cgs.ordinal;

-- name: GetActiveSchemas :many
SELECT cgs.name, cgs.version, ds.spec, ds.usage
FROM config_generation AS cg
     INNER JOIN config_generation_schema AS cgs
           ON cgs.generation_id = cg.id
     INNER JOIN document_schema AS ds
           ON ds.name = cgs.name AND ds.version = cgs.version
WHERE cg.active
ORDER BY cgs.ordinal;

-- name: GetDeprecations :many
SELECT label, enforced
FROM deprecation
ORDER BY label;

-- name: UpsertDeprecation :exec
INSERT INTO deprecation (label, enforced)
VALUES (@label, @enforced)
ON CONFLICT (label) DO UPDATE SET enforced = excluded.enforced;

-- name: GetEnforcedDeprecations :many
SELECT label
FROM deprecation
WHERE enforced;

-- name: GetConfigGenerationSchemasWithSpec :many
SELECT cgs.name, cgs.version, ds.spec, ds.usage
FROM config_generation_schema AS cgs
     INNER JOIN document_schema AS ds
           ON ds.name = cgs.name AND ds.version = cgs.version
WHERE cgs.generation_id = @generation_id
ORDER BY cgs.ordinal;

-- name: InsertCommentThread :execrows
INSERT INTO comment_thread (
      uuid, document_uuid, kind, created, created_by, updated
) VALUES (
      @uuid, @document_uuid, @kind, @created, @created_by, @created
)
ON CONFLICT (uuid) DO NOTHING;

-- name: GetCommentThread :one
SELECT t.uuid, t.document_uuid, t.kind, t.created, t.created_by, t.updated,
       t.resolved, t.resolved_by,
       (SELECT COUNT(*) FROM comment AS c
        WHERE c.thread_uuid = t.uuid AND c.deleted IS NULL)::bigint AS live_comments
FROM comment_thread AS t
WHERE t.uuid = @uuid;

-- name: GetCommentThreadForUpdate :one
SELECT uuid, document_uuid, kind, created, created_by, updated,
       resolved, resolved_by
FROM comment_thread
WHERE uuid = @uuid
FOR UPDATE;

-- name: ListCommentThreads :many
SELECT t.uuid, t.document_uuid, t.kind, t.created, t.created_by, t.updated,
       t.resolved, t.resolved_by,
       (SELECT COUNT(*) FROM comment AS c
        WHERE c.thread_uuid = t.uuid AND c.deleted IS NULL)::bigint AS live_comments
FROM comment_thread AS t
WHERE t.document_uuid = @document_uuid
      AND (@include_resolved::bool OR t.resolved IS NULL)
ORDER BY t.updated DESC, t.uuid DESC;

-- name: TouchCommentThread :exec
UPDATE comment_thread
SET updated = @updated
WHERE uuid = @uuid;

-- name: ResolveCommentThread :exec
UPDATE comment_thread
SET resolved = @resolved,
    resolved_by = @resolved_by,
    updated = @resolved
WHERE uuid = @uuid;

-- name: ReopenCommentThread :exec
UPDATE comment_thread
SET resolved = NULL,
    resolved_by = NULL,
    updated = @updated
WHERE uuid = @uuid;

-- name: InsertComment :execrows
INSERT INTO comment (
      uuid, thread_uuid, author, author_name, created, updated,
      mentioned, payload
) VALUES (
      @uuid, @thread_uuid, @author, @author_name, @created, @created,
      @mentioned, @payload
)
ON CONFLICT (uuid) DO NOTHING;

-- name: GetComment :one
SELECT uuid, thread_uuid, author, author_name, created, updated,
       deleted, deleted_by, mentioned, payload
FROM comment
WHERE uuid = @uuid;

-- name: GetCommentForUpdate :one
SELECT uuid, thread_uuid, author, author_name, created, updated,
       deleted, deleted_by, mentioned, payload
FROM comment
WHERE uuid = @uuid
FOR UPDATE;

-- name: ListComments :many
SELECT uuid, thread_uuid, author, author_name, created, updated,
       deleted, deleted_by, mentioned, payload
FROM comment
WHERE thread_uuid = @thread_uuid
ORDER BY created ASC, uuid ASC;

-- name: ListCommentsByThreads :many
SELECT uuid, thread_uuid, author, author_name, created, updated,
       deleted, deleted_by, mentioned, payload
FROM comment
WHERE thread_uuid = ANY(@thread_uuids::uuid[])
ORDER BY thread_uuid, created ASC, uuid ASC;

-- name: UpdateComment :exec
UPDATE comment
SET payload = @payload,
    mentioned = @mentioned,
    updated = @updated
WHERE uuid = @uuid;

-- name: DeleteComment :exec
UPDATE comment
SET deleted = @deleted,
    deleted_by = @deleted_by
WHERE uuid = @uuid;

-- name: ListMentions :many
SELECT c.uuid, c.thread_uuid, t.document_uuid, c.author, c.author_name,
       c.created
FROM comment AS c
     INNER JOIN comment_thread AS t ON t.uuid = c.thread_uuid
WHERE c.mentioned @> ARRAY[@subject::text]
      AND c.deleted IS NULL
      AND (sqlc.narg('before')::timestamptz IS NULL
           OR c.created < sqlc.narg('before')::timestamptz)
ORDER BY c.created DESC, c.uuid DESC
LIMIT sqlc.arg('limit')::bigint;

-- name: NextNotificationID :one
INSERT INTO notification_sequence(
      key, last_id
) VALUES (
      @key, 1
)
ON CONFLICT(key)
DO UPDATE SET
  last_id = notification_sequence.last_id + 1
RETURNING last_id;

-- name: GetNotificationLastID :one
SELECT last_id
FROM notification_sequence
WHERE key = @key;

-- name: InsertNotification :execrows
INSERT INTO notification (
      key, id, kind, document_uuid, document_type, refs, actor,
      event_uuid, created, meta
) VALUES (
      @key, @id, @kind, @document_uuid, @document_type, @refs, @actor,
      @event_uuid, @created, @meta
)
ON CONFLICT (key, event_uuid) DO NOTHING;

-- name: ListNotificationsAfterID :many
SELECT key, id, kind, document_uuid, document_type, refs, actor,
       event_uuid, created, meta
FROM notification
WHERE key = @key
      AND id > @after_id
      AND created >= @not_before
ORDER BY id ASC
LIMIT sqlc.arg('limit')::bigint;

-- name: ListNotificationsBefore :many
-- Each key's newest rows come from notification_key_created_idx, then the
-- union is ordered and cut; a key = ANY(...) over the whole table would walk
-- the global created index instead. The position is compared as a row, so
-- an empty before_key with a zero before_id is the rows created strictly
-- before before: no key sorts below the empty string.
SELECT n.key, n.id, n.kind, n.document_uuid, n.document_type, n.refs,
       n.actor, n.event_uuid, n.created, n.meta
FROM (SELECT DISTINCT unnest(@keys::text[]) AS key) AS k
CROSS JOIN LATERAL (
     SELECT t.key, t.id, t.kind, t.document_uuid, t.document_type, t.refs,
            t.actor, t.event_uuid, t.created, t.meta
     FROM notification AS t
     WHERE t.key = k.key
           AND t.created <= @before
           AND (t.created, t.key, t.id)
               < (@before, @before_key::text, @before_id::bigint)
     ORDER BY t.created DESC, t.id DESC
     LIMIT sqlc.arg('limit')::bigint
) AS n
ORDER BY n.created DESC, n.key DESC, n.id DESC
LIMIT sqlc.arg('limit')::bigint;

-- name: ListNotifiedKeys :many
SELECT key
FROM notification
WHERE key = ANY(@keys::text[])
      AND event_uuid = @event_uuid;

-- name: ListDocumentSubscribers :many
SELECT DISTINCT subject
FROM notification_subscription
WHERE document_uuid = @document_uuid
      AND (expires_at IS NULL OR expires_at > @now)
      AND (kind_prefix = ''
           OR kind_prefix = @kind::text
           OR starts_with(@kind::text, kind_prefix || '.'))
      AND (ref_uuid = '00000000-0000-0000-0000-000000000000'
           OR ref_uuid = ANY(@refs::uuid[]))
      AND (NOT doc_only OR cardinality(@refs::uuid[]) = 0)
ORDER BY subject;

-- name: UpsertSubscription :one
INSERT INTO notification_subscription (
      subject, document_uuid, kind_prefix, ref_uuid, doc_only, expires_at
) VALUES (
      @subject, @document_uuid, @kind_prefix, @ref_uuid, @doc_only, @expires_at
)
ON CONFLICT (subject, document_uuid, kind_prefix, ref_uuid, doc_only) DO UPDATE
SET expires_at = CASE
      WHEN notification_subscription.expires_at IS NULL
           OR EXCLUDED.expires_at IS NULL THEN NULL
      ELSE GREATEST(notification_subscription.expires_at, EXCLUDED.expires_at)
    END
RETURNING subject, document_uuid, kind_prefix, ref_uuid, doc_only, expires_at;

-- name: DeleteSubscription :execrows
DELETE FROM notification_subscription
WHERE subject = @subject
      AND document_uuid = @document_uuid
      AND kind_prefix = @kind_prefix
      AND ref_uuid = @ref_uuid
      AND doc_only = @doc_only;

-- name: ListSubscriptions :many
SELECT subject, document_uuid, kind_prefix, ref_uuid, doc_only, expires_at
FROM notification_subscription
WHERE subject = @subject
      AND (expires_at IS NULL OR expires_at > @now)
ORDER BY document_uuid, kind_prefix, ref_uuid, doc_only;

-- name: GetNotificationCursors :many
SELECT subject, key, position
FROM notification_cursor
WHERE subject = @subject;

-- name: BumpNotificationCursor :exec
INSERT INTO notification_cursor (
      subject, key, position
) VALUES (
      @subject, @key, @position
)
ON CONFLICT (subject, key) DO UPDATE
SET position = GREATEST(notification_cursor.position, EXCLUDED.position);

-- name: DeleteExpiredSubscriptions :execrows
DELETE FROM notification_subscription
WHERE (subject, document_uuid, kind_prefix, ref_uuid, doc_only) IN (
      SELECT s.subject, s.document_uuid, s.kind_prefix, s.ref_uuid, s.doc_only
      FROM notification_subscription AS s
      WHERE s.expires_at <= @now
      LIMIT sqlc.arg('limit')::bigint
      FOR UPDATE SKIP LOCKED
)
      AND expires_at <= @now;

-- name: DeleteOldNotifications :execrows
DELETE FROM notification
WHERE (key, id) IN (
      SELECT n.key, n.id
      FROM notification AS n
      WHERE n.created < @before
      LIMIT sqlc.arg('limit')::bigint
);
