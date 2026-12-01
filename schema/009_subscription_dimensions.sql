-- A subscription narrows on three more dimensions, which join the key: the
-- kind of the event, a uuid among its refs, and whether it carries no refs
-- at all. The defaults mean "everything on the document", so every existing
-- row keeps its meaning:
--
--   kind_prefix  '' matches every kind, else the kind itself or a prefix of
--                it that ends on a label boundary.
--   ref_uuid     the nil uuid matches every event, else an event that has
--                the uuid among its refs.
--   doc_only     true matches only events without refs.
--
-- None of them is nullable: a NULL cannot sit in a primary key, and an
-- exact-tuple query would silently miss a row that had one.

ALTER TABLE notification_subscription
  ADD COLUMN kind_prefix text not null default '',
  ADD COLUMN ref_uuid uuid not null
    default '00000000-0000-0000-0000-000000000000',
  ADD COLUMN doc_only boolean not null default false;

ALTER TABLE notification_subscription
  DROP CONSTRAINT notification_subscription_pkey,
  ADD PRIMARY KEY (subject, document_uuid, kind_prefix, ref_uuid, doc_only);

---- create above / drop below ----

DELETE FROM notification_subscription
WHERE kind_prefix <> ''
      OR ref_uuid <> '00000000-0000-0000-0000-000000000000'
      OR doc_only;

ALTER TABLE notification_subscription
  DROP CONSTRAINT notification_subscription_pkey,
  ADD PRIMARY KEY (subject, document_uuid);

ALTER TABLE notification_subscription
  DROP COLUMN doc_only,
  DROP COLUMN ref_uuid,
  DROP COLUMN kind_prefix;
