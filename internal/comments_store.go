package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine/pg"
)

// Interface guard.
var _ CommentsStore = &PGStore{}

// CreateComment implements [CommentsStore]. It posts the comment to the
// thread comment.ThreadUUID, creating the thread on documentUUID with kind
// when it does not exist yet; for an existing thread documentUUID may be
// the nil uuid, otherwise it must match the thread's document. A missing
// thread without a documentUUID is ErrCommentThreadNotFound.
//
// The comment uuid makes the post idempotent: a stored comment with the
// same uuid, thread and payload is answered as if it had just been
// created, and one with another thread or payload is ErrCommentConflict.
// Posting to a resolved thread reopens it.
//
// A post subscribes its author and the users it mentions to the thread,
// see subscribeToThread, and writes a created event to the feed, and a post
// that reopens the thread a reopened event after it, see
// writeCommentEvents. A repeat writes nothing.
func (s *PGStore) CreateComment(
	ctx context.Context, comment Comment,
	documentUUID uuid.UUID, kind string,
) (*Comment, *CommentThread, error) {
	mentioned, err := mentionedSubjects(comment.Payload)
	if err != nil {
		return nil, nil, err
	}

	var (
		created *Comment
		thread  *CommentThread
		written int
	)

	err = pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		written = 0

		// The thread row lock is the only data row lock the post
		// takes; the thread subscription upserts follow it, and the
		// feed's sequence rows come after those, last. It
		// serialises posts to one thread, so the timestamp taken after
		// it orders comments in commit order.
		row, threadCreated, err := lockOrCreateThread(ctx, q,
			comment.ThreadUUID, documentUUID, kind, comment.Author)
		if err != nil {
			return err
		}

		if documentUUID != uuid.Nil && row.DocumentUuid != documentUUID {
			return ErrCommentThreadConflict
		}

		now := time.Now()

		inserted, err := q.InsertComment(ctx, postgres.InsertCommentParams{
			UUID:       comment.UUID,
			ThreadUuid: row.UUID,
			Author:     comment.Author,
			AuthorName: comment.AuthorName,
			Created:    pg.Time(now),
			Mentioned:  mentioned,
			Payload:    comment.Payload,
		})
		if err != nil {
			return fmt.Errorf("insert comment: %w", err)
		}

		if inserted == 0 {
			// A retry of a post whose response was lost, or a uuid
			// reused for something else. Nothing has been written.
			existing, err := existingComment(ctx, q, comment)
			if err != nil {
				return err
			}

			created = existing

			thread, err = getThread(ctx, q, row.UUID)

			return err
		}

		reopened := row.Resolved.Valid

		switch {
		case threadCreated:
			// Created with updated set to now, nothing to bump.
		case reopened:
			err = q.ReopenCommentThread(ctx, postgres.ReopenCommentThreadParams{
				Updated: pg.Time(now),
				UUID:    row.UUID,
			})
			if err != nil {
				return fmt.Errorf("reopen thread: %w", err)
			}
		default:
			err = q.TouchCommentThread(ctx, postgres.TouchCommentThreadParams{
				Updated: pg.Time(now),
				UUID:    row.UUID,
			})
			if err != nil {
				return fmt.Errorf("touch thread: %w", err)
			}
		}

		created, err = getComment(ctx, q, comment.UUID)
		if err != nil {
			return err
		}

		thread, err = getThread(ctx, q, row.UUID)
		if err != nil {
			return err
		}

		// The author and the newly mentioned users hear the
		// replies: plain row writes after the thread lock, before the
		// keys are resolved, so the sequence rows stay the last locks.
		err = s.subscribeToThread(ctx, q, row.DocumentUuid, row.UUID,
			append([]string{comment.Author}, mentioned...))
		if err != nil {
			return err
		}

		changes := []commentChange{{
			Kind:         CommentEventKindCreated,
			DocumentUUID: row.DocumentUuid,
			ThreadUUID:   row.UUID,
			CommentUUID:  comment.UUID,
			Actor:        comment.Author,
			Mentioned:    mentioned,
		}}

		if reopened {
			changes = append(changes, commentChange{
				Kind:         CommentEventKindReopened,
				DocumentUUID: row.DocumentUuid,
				ThreadUUID:   row.UUID,
				Actor:        comment.Author,
			})
		}

		written, err = writeCommentEvents(ctx, q, changes...)

		return err
	})
	if err != nil {
		return nil, nil, err
	}

	s.countNotifications(NotificationFamilyComments, written)

	return created, thread, nil
}

// lockOrCreateThread row-locks the thread, creating it first when it does
// not exist and documentUUID is set. Two posts racing to create one thread
// both succeed: the loser's insert waits for the winner to commit, does
// nothing, and the re-read under the lock finds the winner's thread. The
// returned flag reports whether this transaction created it.
func lockOrCreateThread(
	ctx context.Context, q *postgres.Queries,
	threadUUID uuid.UUID, documentUUID uuid.UUID,
	kind string, author string,
) (postgres.CommentThread, bool, error) {
	row, err := q.GetCommentThreadForUpdate(ctx, threadUUID)

	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Created below.
	case err != nil:
		return row, false, fmt.Errorf("lock thread: %w", err)
	default:
		return row, false, nil
	}

	if documentUUID == uuid.Nil {
		return row, false, ErrCommentThreadNotFound
	}

	inserted, err := q.InsertCommentThread(ctx, postgres.InsertCommentThreadParams{
		UUID:         threadUUID,
		DocumentUuid: documentUUID,
		Kind:         kind,
		Created:      pg.Time(time.Now()),
		CreatedBy:    author,
	})
	if err != nil {
		return row, false, fmt.Errorf("insert thread: %w", err)
	}

	row, err = q.GetCommentThreadForUpdate(ctx, threadUUID)
	if err != nil {
		return row, false, fmt.Errorf("lock created thread: %w", err)
	}

	return row, inserted == 1, nil
}

// existingComment answers a post whose comment uuid is already stored: the
// stored comment when it is in the same thread with an equal payload,
// otherwise ErrCommentConflict.
func existingComment(
	ctx context.Context, q *postgres.Queries, comment Comment,
) (*Comment, error) {
	stored, err := q.GetComment(ctx, comment.UUID)
	if err != nil {
		return nil, fmt.Errorf("get stored comment: %w", err)
	}

	if stored.ThreadUuid != comment.ThreadUUID {
		return nil, ErrCommentConflict
	}

	same, err := sameJSON(stored.Payload, comment.Payload)
	if err != nil {
		return nil, err
	}

	if !same {
		return nil, ErrCommentConflict
	}

	c := commentFromRow(stored)

	return &c, nil
}

// sameJSON reports whether two JSON documents are equal irrespective of
// whitespace and object key order, as jsonb equality is. The stored side
// comes back from jsonb in its normalised form.
func sameJSON(a []byte, b []byte) (bool, error) {
	ca, err := canonicalJSON(a)
	if err != nil {
		return false, fmt.Errorf("canonicalise stored payload: %w", err)
	}

	cb, err := canonicalJSON(b)
	if err != nil {
		return false, fmt.Errorf("canonicalise payload: %w", err)
	}

	return bytes.Equal(ca, cb), nil
}

func canonicalJSON(data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	var v any

	err := dec.Decode(&v)
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	// Marshal sorts object keys.
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}

	return out, nil
}

// UpdateComment implements [CommentsStore]. Only the author may replace
// the payload, otherwise ErrNotCommentAuthor; a deleted comment is
// ErrCommentDeleted. Mentions are derived again from the new payload.
//
// An edit refreshes the author's thread subscription and subscribes the
// users the new payload mentions that the old one did not, see
// subscribeToThread. It writes an updated event to the feed, addressed to
// the thread's and the document's subscribers and to those newly mentioned
// users.
func (s *PGStore) UpdateComment(
	ctx context.Context, commentUUID uuid.UUID,
	author string, payload json.RawMessage,
) (*Comment, error) {
	mentioned, err := mentionedSubjects(payload)
	if err != nil {
		return nil, err
	}

	var (
		updated *Comment
		written int
	)

	err = pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		// Locks the comment row, then the thread row when touching
		// it, then writes the thread subscriptions, then locks the
		// feed's sequence rows.
		row, err := lockComment(ctx, q, commentUUID)
		if err != nil {
			return err
		}

		if row.Deleted.Valid {
			return ErrCommentDeleted
		}

		if row.Author != author {
			return ErrNotCommentAuthor
		}

		now := time.Now()

		err = q.UpdateComment(ctx, postgres.UpdateCommentParams{
			Payload:   payload,
			Mentioned: mentioned,
			Updated:   pg.Time(now),
			UUID:      commentUUID,
		})
		if err != nil {
			return fmt.Errorf("update comment: %w", err)
		}

		err = touchThread(ctx, q, row.ThreadUuid, now)
		if err != nil {
			return err
		}

		updated, err = getComment(ctx, q, commentUUID)
		if err != nil {
			return err
		}

		thread, err := getThread(ctx, q, row.ThreadUuid)
		if err != nil {
			return err
		}

		added := newlyMentioned(row.Mentioned, mentioned)

		err = s.subscribeToThread(ctx, q, thread.DocumentUUID, thread.UUID,
			append([]string{author}, added...))
		if err != nil {
			return err
		}

		written, err = writeCommentEvents(ctx, q, commentChange{
			Kind:         CommentEventKindUpdated,
			DocumentUUID: thread.DocumentUUID,
			ThreadUUID:   thread.UUID,
			CommentUUID:  commentUUID,
			Actor:        author,
			Mentioned:    added,
		})

		return err
	})
	if err != nil {
		return nil, err
	}

	s.countNotifications(NotificationFamilyComments, written)

	return updated, nil
}

// newlyMentioned returns the subjects in mentioned that are not in before.
func newlyMentioned(before []string, mentioned []string) []string {
	var added []string

	for _, subject := range mentioned {
		if slices.Contains(before, subject) {
			continue
		}

		added = append(added, subject)
	}

	return added
}

// DeleteComment implements [CommentsStore]. The author may delete their
// own comment, and an actor with mayDeleteOthers any comment; anyone else
// gets ErrNotCommentAuthor. The comment stays in its thread without its
// payload. Deleting a deleted comment is a successful no-op.
//
// A delete writes a deleted event to the feed, addressed to the
// document's subscribers; a no-op writes nothing.
func (s *PGStore) DeleteComment(
	ctx context.Context, commentUUID uuid.UUID,
	actor string, mayDeleteOthers bool,
) error {
	var written int

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		written = 0

		// Locks the comment row, then the thread row when touching
		// it, then the feed's sequence rows.
		row, err := lockComment(ctx, q, commentUUID)
		if err != nil {
			return err
		}

		if row.Author != actor && !mayDeleteOthers {
			return ErrNotCommentAuthor
		}

		if row.Deleted.Valid {
			return nil
		}

		now := time.Now()

		err = q.DeleteComment(ctx, postgres.DeleteCommentParams{
			Deleted:   pg.Time(now),
			DeletedBy: pg.Text(actor),
			UUID:      commentUUID,
		})
		if err != nil {
			return fmt.Errorf("delete comment: %w", err)
		}

		err = touchThread(ctx, q, row.ThreadUuid, now)
		if err != nil {
			return err
		}

		thread, err := getThread(ctx, q, row.ThreadUuid)
		if err != nil {
			return err
		}

		written, err = writeCommentEvents(ctx, q, commentChange{
			Kind:         CommentEventKindDeleted,
			DocumentUUID: thread.DocumentUUID,
			ThreadUUID:   thread.UUID,
			CommentUUID:  commentUUID,
			Actor:        actor,
		})

		return err
	})
	if err != nil {
		return err
	}

	s.countNotifications(NotificationFamilyComments, written)

	return nil
}

// lockComment row-locks a comment for an edit or a delete.
func lockComment(
	ctx context.Context, q *postgres.Queries, commentUUID uuid.UUID,
) (postgres.Comment, error) {
	row, err := q.GetCommentForUpdate(ctx, commentUUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrCommentNotFound
	}

	if err != nil {
		return row, fmt.Errorf("lock comment: %w", err)
	}

	return row, nil
}

// touchThread bumps the thread's updated time after a comment change.
func touchThread(
	ctx context.Context, q *postgres.Queries,
	threadUUID uuid.UUID, now time.Time,
) error {
	err := q.TouchCommentThread(ctx, postgres.TouchCommentThreadParams{
		Updated: pg.Time(now),
		UUID:    threadUUID,
	})
	if err != nil {
		return fmt.Errorf("touch thread: %w", err)
	}

	return nil
}

// ResolveThread implements [CommentsStore]. Resolving a resolved thread is
// a successful no-op. A resolve writes a resolved event to the feed,
// addressed to the document's subscribers; a no-op writes nothing.
func (s *PGStore) ResolveThread(
	ctx context.Context, threadUUID uuid.UUID, actor string,
) (*CommentThread, error) {
	return s.setThreadResolved(ctx, threadUUID, actor, true)
}

// ReopenThread implements [CommentsStore]. Reopening an open thread is a
// successful no-op. A reopen writes a reopened event to the feed,
// addressed to the document's subscribers; a no-op writes nothing.
func (s *PGStore) ReopenThread(
	ctx context.Context, threadUUID uuid.UUID, actor string,
) (*CommentThread, error) {
	return s.setThreadResolved(ctx, threadUUID, actor, false)
}

func (s *PGStore) setThreadResolved(
	ctx context.Context, threadUUID uuid.UUID,
	actor string, resolve bool,
) (*CommentThread, error) {
	var (
		thread  *CommentThread
		written int
	)

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		written = 0

		// Locks the thread row, then the feed's sequence rows.
		row, err := q.GetCommentThreadForUpdate(ctx, threadUUID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCommentThreadNotFound
		}

		if err != nil {
			return fmt.Errorf("lock thread: %w", err)
		}

		changed := row.Resolved.Valid != resolve

		if changed {
			now := time.Now()

			if resolve {
				err = q.ResolveCommentThread(ctx, postgres.ResolveCommentThreadParams{
					Resolved:   pg.Time(now),
					ResolvedBy: pg.Text(actor),
					UUID:       threadUUID,
				})
			} else {
				err = q.ReopenCommentThread(ctx, postgres.ReopenCommentThreadParams{
					Updated: pg.Time(now),
					UUID:    threadUUID,
				})
			}

			if err != nil {
				return fmt.Errorf("update thread: %w", err)
			}
		}

		thread, err = getThread(ctx, q, threadUUID)
		if err != nil {
			return err
		}

		if !changed {
			return nil
		}

		kind := CommentEventKindReopened
		if resolve {
			kind = CommentEventKindResolved
		}

		written, err = writeCommentEvents(ctx, q, commentChange{
			Kind:         kind,
			DocumentUUID: thread.DocumentUUID,
			ThreadUUID:   thread.UUID,
			Actor:        actor,
		})

		return err
	})
	if err != nil {
		return nil, err
	}

	s.countNotifications(NotificationFamilyComments, written)

	return thread, nil
}

// subscribeToThread subscribes the subjects that are user uris to the
// thread: the tuple (document, no kind prefix, the thread's uuid, not doc
// only), expiring after the store's thread subscription TTL. An existing
// subscription is refreshed by the upsert's rule, so a permanent or longer
// one is never shortened. It runs inside the comment write's transaction
// after the thread row is locked and before the feed's keys are resolved,
// so the author's subscription exists when they are; the actor is removed
// from the keys all the same. The upserts are row writes in subject order,
// not locks the fan-out contends with.
//
// A mentioned user is subscribed without asking the repository whether
// they may read the document, as a self-subscribe is: the rows the
// subscription produces carry references, never content.
func (s *PGStore) subscribeToThread(
	ctx context.Context, q *postgres.Queries,
	documentUUID uuid.UUID, threadUUID uuid.UUID, subjects []string,
) error {
	users := mentionedUsers(subjects)
	if len(users) == 0 {
		return nil
	}

	slices.Sort(users)
	users = slices.Compact(users)

	expires := time.Now().Add(s.threadSubscriptionTTL)

	subs := make([]Subscription, len(users))

	for i, subject := range users {
		subs[i] = Subscription{
			Subject:      subject,
			DocumentUUID: documentUUID,
			RefUUID:      threadUUID,
			Expires:      &expires,
		}
	}

	_, err := upsertSubscriptions(ctx, q, subs)
	if err != nil {
		return fmt.Errorf("subscribe to the thread: %w", err)
	}

	return nil
}

// commentChange is a comment write as the feed sees it. CommentUUID is the
// nil uuid for a change to the thread itself. Mentioned holds the subjects
// the write mentions newly: all of a new comment's mentions, the added ones
// on an edit, none otherwise.
type commentChange struct {
	Kind         string
	DocumentUUID uuid.UUID
	ThreadUUID   uuid.UUID
	CommentUUID  uuid.UUID
	Actor        string
	Mentioned    []string
}

// writeCommentEvents writes each change to the feed as one event, inside
// the comment write's transaction, and returns the number of rows written
// for the caller to count after commit. It runs after the comment and
// thread rows are written: the sequence rows insertNotifications locks are
// the last locks of the transaction.
//
// Every change's keys are resolved before any sequence row is locked, each
// from the subscribers that match its own kind and refs (see
// commentEventKeys). With more than one change, the sequence rows of all
// their keys are then locked together in sorted order, before the first
// event is written: the events address different key sets, and writing them
// one by one would lock the second event's rows after the first's, out of
// sorted order. Resolving all keys first also means a subscriber committed
// while the write waits on a sequence row is addressed by none of them.
//
// The events carry the thread's document uuid but no document type, which
// threads do not store. Their refs are the thread, the comment when there is
// one, and a mention per newly mentioned user, carrying the user's uri and
// the uuid derived from it.
func writeCommentEvents(
	ctx context.Context, q *postgres.Queries, changes ...commentChange,
) (int, error) {
	events := make([]NotificationSourceEvent, len(changes))
	keys := make([][]string, len(changes))

	var allKeys []string

	for i, change := range changes {
		events[i] = NotificationSourceEvent{
			Family:       NotificationFamilyComments,
			Kind:         change.Kind,
			DocumentUUID: change.DocumentUUID,
			Refs:         commentEventRefs(change),
			Actor:        change.Actor,
			EventUUID:    uuid.New(),
		}

		subscribers, err := listDocumentSubscribers(ctx, q,
			change.DocumentUUID, change.Kind, events[i].Refs)
		if err != nil {
			return 0, err
		}

		keys[i] = commentEventKeys(subscribers, change)
		allKeys = append(allKeys, keys[i]...)
	}

	if len(changes) > 1 {
		err := lockNotificationSequences(ctx, q, allKeys)
		if err != nil {
			return 0, err
		}
	}

	var written int

	for i, event := range events {
		rows, err := insertNotifications(ctx, q, event, keys[i])
		if err != nil {
			return 0, fmt.Errorf("write %s feed rows: %w", event.Kind, err)
		}

		written += len(rows)
	}

	return written, nil
}

// commentEventRefs returns the refs of a change's event: the thread, the
// comment when there is one, and a mention per newly mentioned user uri.
func commentEventRefs(change commentChange) []NotificationReference {
	refs := []NotificationReference{{
		Rel:  CommentRefThread,
		UUID: change.ThreadUUID,
	}}

	if change.CommentUUID != uuid.Nil {
		refs = append(refs, NotificationReference{
			Rel:  CommentRefComment,
			UUID: change.CommentUUID,
		})
	}

	for _, subject := range mentionedUsers(change.Mentioned) {
		refs = append(refs, NotificationReference{
			Rel:  CommentRefMention,
			UUID: referenceUUIDForURI(subject),
			URI:  subject,
		})
	}

	return refs
}

// commentEventKeys returns the feed keys a comment change is written
// under: the document's subscribers that match the change's event and the
// newly mentioned users, without the actor, who never gets a row for their
// own change. A reader who is both gets one row, as the event is written
// once. Thread participants need nothing here: the writes subscribe them
// to the thread (subscribeToThread), and the event's thread ref makes them
// subscribers.
func commentEventKeys(subscribers []string, change commentChange) []string {
	keys := slices.Clone(subscribers)

	keys = append(keys, mentionedUsers(change.Mentioned)...)

	keys = slices.DeleteFunc(keys, func(key string) bool {
		return key == change.Actor
	})

	slices.Sort(keys)

	return slices.Compact(keys)
}

// mentionedUsers returns the mentioned subjects that are user uris. A
// mention of anything else, a unit say, is kept in the comment but neither
// addressed nor referenced on the feed.
func mentionedUsers(mentioned []string) []string {
	var users []string

	for _, subject := range mentioned {
		if !isUserURI(subject) {
			continue
		}

		users = append(users, subject)
	}

	return users
}

// GetCommentDocument implements [CommentsStore]. It answers the uuid of
// the document a comment's thread is on, deleted comments included, which
// is what access to the comment is checked against. An unknown comment is
// ErrCommentNotFound.
func (s *PGStore) GetCommentDocument(
	ctx context.Context, commentUUID uuid.UUID,
) (uuid.UUID, error) {
	comment, err := getComment(ctx, s.q, commentUUID)
	if err != nil {
		return uuid.Nil, err
	}

	thread, err := getThread(ctx, s.q, comment.ThreadUUID)
	if err != nil {
		return uuid.Nil, err
	}

	return thread.DocumentUUID, nil
}

// GetThread implements [CommentsStore]. The thread carries its comments
// oldest first, deleted ones included without their payload.
func (s *PGStore) GetThread(
	ctx context.Context, threadUUID uuid.UUID,
) (*CommentThread, error) {
	thread, err := getThread(ctx, s.q, threadUUID)
	if err != nil {
		return nil, err
	}

	rows, err := s.q.ListComments(ctx, threadUUID)
	if err != nil {
		return nil, fmt.Errorf("list comments: %w", err)
	}

	thread.Comments = make([]Comment, len(rows))

	for i, r := range rows {
		thread.Comments[i] = commentFromRow(r)
	}

	return thread, nil
}

// ListThreads implements [CommentsStore]. Threads come most recently
// updated first, each with its comments oldest first; resolved threads are
// left out unless includeResolved is set.
func (s *PGStore) ListThreads(
	ctx context.Context, documentUUID uuid.UUID, includeResolved bool,
) ([]CommentThread, error) {
	rows, err := s.q.ListCommentThreads(ctx, postgres.ListCommentThreadsParams{
		DocumentUuid:    documentUUID,
		IncludeResolved: includeResolved,
	})
	if err != nil {
		return nil, fmt.Errorf("list threads: %w", err)
	}

	threads := make([]CommentThread, len(rows))
	uuids := make([]uuid.UUID, len(rows))
	index := make(map[uuid.UUID]int, len(rows))

	for i, r := range rows {
		threads[i] = threadFromRow(postgres.GetCommentThreadRow(r))
		uuids[i] = r.UUID
		index[r.UUID] = i
	}

	if len(rows) == 0 {
		return threads, nil
	}

	comments, err := s.q.ListCommentsByThreads(ctx, uuids)
	if err != nil {
		return nil, fmt.Errorf("list comments: %w", err)
	}

	for _, c := range comments {
		i, ok := index[c.ThreadUuid]
		if !ok {
			continue
		}

		threads[i].Comments = append(threads[i].Comments, commentFromRow(c))
	}

	return threads, nil
}

// ListMentions implements [CommentsStore]. It lists references to the live
// comments that mention the subject, newest first, created before the
// given time; the zero time lists from the newest.
func (s *PGStore) ListMentions(
	ctx context.Context, subject string, before time.Time, size int64,
) ([]Mention, error) {
	rows, err := s.q.ListMentions(ctx, postgres.ListMentionsParams{
		Subject: subject,
		Before:  pg.TimeOrNull(before),
		Limit:   size,
	})
	if err != nil {
		return nil, fmt.Errorf("list mentions: %w", err)
	}

	mentions := make([]Mention, len(rows))

	for i, r := range rows {
		mentions[i] = Mention{
			CommentUUID:  r.UUID,
			ThreadUUID:   r.ThreadUuid,
			DocumentUUID: r.DocumentUuid,
			Author:       r.Author,
			AuthorName:   r.AuthorName,
			Created:      r.Created.Time,
		}
	}

	return mentions, nil
}

func getThread(
	ctx context.Context, q *postgres.Queries, threadUUID uuid.UUID,
) (*CommentThread, error) {
	row, err := q.GetCommentThread(ctx, threadUUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCommentThreadNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("get thread: %w", err)
	}

	thread := threadFromRow(row)

	return &thread, nil
}

func getComment(
	ctx context.Context, q *postgres.Queries, commentUUID uuid.UUID,
) (*Comment, error) {
	row, err := q.GetComment(ctx, commentUUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCommentNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("get comment: %w", err)
	}

	c := commentFromRow(row)

	return &c, nil
}

func threadFromRow(r postgres.GetCommentThreadRow) CommentThread {
	return CommentThread{
		UUID:         r.UUID,
		DocumentUUID: r.DocumentUuid,
		Kind:         r.Kind,
		Created:      r.Created.Time,
		CreatedBy:    r.CreatedBy,
		Updated:      r.Updated.Time,
		Resolved:     timePointer(r.Resolved),
		ResolvedBy:   r.ResolvedBy.String,
		LiveComments: r.LiveComments,
	}
}

// commentFromRow is the one place a comment row becomes a Comment, and
// where a deleted comment loses its payload and its mentions, which are
// part of what was deleted.
func commentFromRow(r postgres.Comment) Comment {
	c := Comment{
		UUID:       r.UUID,
		ThreadUUID: r.ThreadUuid,
		Author:     r.Author,
		AuthorName: r.AuthorName,
		Created:    r.Created.Time,
		Updated:    r.Updated.Time,
		Deleted:    timePointer(r.Deleted),
		DeletedBy:  r.DeletedBy.String,
		Mentioned:  r.Mentioned,
		Payload:    r.Payload,
	}

	if c.Deleted != nil {
		c.Mentioned = nil
		c.Payload = nil
	}

	return c
}

func timePointer(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}

	v := t.Time

	return &v
}

// commentPayload is the part of a core/comment document that mentions are
// read from.
type commentPayload struct {
	Content []struct {
		Links []struct {
			Rel string `json:"rel"`
			URI string `json:"uri"`
		} `json:"links"`
	} `json:"content"`
}

// mentionedSubjects derives the subjects a comment payload mentions: the
// uri of every link with rel "mention" in every content block,
// deduplicated and sorted. The handler has validated the payload, so this
// only extracts. The result is never nil, since the column is not null.
func mentionedSubjects(payload json.RawMessage) ([]string, error) {
	var doc commentPayload

	err := json.Unmarshal(payload, &doc)
	if err != nil {
		return nil, fmt.Errorf("decode comment payload: %w", err)
	}

	subjects := []string{}

	for _, block := range doc.Content {
		for _, link := range block.Links {
			if link.Rel != linkRelMention || link.URI == "" {
				continue
			}

			subjects = append(subjects, link.URI)
		}
	}

	slices.Sort(subjects)

	return slices.Compact(subjects), nil
}
