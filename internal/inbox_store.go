package internal

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine/pg"
)

// Interface guard.
var _ InboxStore = &PGStore{}

// sequenceInbox is the sequence_counter row that hands out inbox message
// ids: one commit-ordered id space across every recipient.
const sequenceInbox = "inbox"

// inboxMessageStateFK is the constraint that fails when a state row is
// written for a message the cleaner has just deleted.
const inboxMessageStateFK = "inbox_message_state_message_id_fkey"

// SendInboxMessage implements [InboxStore]. It returns the id of the stored
// message, or of the message already stored for the same recipient and
// payload uuid, so a retried send is answered like the original. A stored
// message with the same uuid but a different payload is
// ErrInboxMessageConflict.
func (s *PGStore) SendInboxMessage(
	ctx context.Context, message InboxMessage,
) (int64, error) {
	lookup := postgres.GetInboxMessageForRecipientParams{
		Payload:   message.Payload,
		Recipient: message.Recipient,
		UUID:      message.UUID,
	}

	// A retry of a send whose response was lost is the common duplicate;
	// answer it without touching the counter.
	id, found, err := existingInboxMessage(ctx, s.q, lookup)
	if err != nil {
		return 0, err
	}

	if found {
		return id, nil
	}

	var written int

	err = pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		// The counter is the first lock this transaction takes and
		// the recipient's feed sequence row the last; it locks no data
		// row in between. The counter serialises every inbox send, so
		// the uuid check below cannot race another send of the same
		// document. Unlike the eventlog counter it need not come last:
		// no other writer takes it, so nothing holding a sequence row
		// can be waiting for it, and every writer of the feed, comment
		// writes and Ingest included, takes its sequence rows last and
		// in sorted key order. A send waiting on a sequence row
		// therefore waits on a writer that waits on nothing the send
		// holds, and cannot deadlock.
		next, err := q.ReserveSequenceValues(ctx, postgres.ReserveSequenceValuesParams{
			Name:  sequenceInbox,
			Count: 1,
		})
		if err != nil {
			return fmt.Errorf("reserve inbox message id: %w", err)
		}

		existing, found, err := existingInboxMessage(ctx, q, lookup)
		if err != nil {
			return err
		}

		if found {
			// Lost the race to another send of the same document.
			// Roll back so the reserved id is handed back to the
			// counter, and answer with the message that won.
			id = existing

			return errInboxMessageExists
		}

		err = q.InsertInboxMessage(ctx, postgres.InsertInboxMessageParams{
			ID:        next,
			UUID:      message.UUID,
			Recipient: message.Recipient,
			Created:   pg.Time(message.Created),
			CreatedBy: message.CreatedBy,
			Payload:   message.Payload,
		})
		if err != nil {
			return fmt.Errorf("insert inbox message: %w", err)
		}

		id = next

		written, err = writeInboxEvent(ctx, q, message.Recipient,
			InboxEventKindReceived, next, message.UUID, message.CreatedBy)

		return err
	})
	if errors.Is(err, errInboxMessageExists) {
		return id, nil
	}

	if err != nil {
		return 0, err
	}

	s.countNotifications(NotificationFamilyInbox, written)

	return id, nil
}

// writeInboxEvent writes one inbox event under key inside the caller's
// transaction, as its last lock, and returns the number of rows written
// for the caller to count after commit. The event is about the message
// uuid, has no refs and carries the message id in its meta. The actor is
// not left out: a message sent to the sender's own key or to one of their
// units reaches them like any reader.
//
// A key that is not a feed key gets nothing. SendMessage refuses such a
// recipient, so this only guards a subject the token claims could ever
// produce outside the three user uri forms; there is no feed for it.
func writeInboxEvent(
	ctx context.Context, q *postgres.Queries,
	key string, kind string, id int64, messageUUID uuid.UUID, actor string,
) (int, error) {
	if !isFeedKey(key) {
		return 0, nil
	}

	rows, err := insertNotifications(ctx, q, []addressedEvent{{
		Event: NotificationSourceEvent{
			Family:       NotificationFamilyInbox,
			Kind:         kind,
			DocumentUUID: messageUUID,
			DocumentType: InboxDocumentType,
			Actor:        actor,
			EventUUID:    uuid.New(),
			Meta: map[string]string{
				InboxEventMetaID: strconv.FormatInt(id, 10),
			},
		},
		Keys: []string{key},
	}})
	if err != nil {
		return 0, fmt.Errorf("write inbox feed row: %w", err)
	}

	return len(rows), nil
}

// errInboxMessageExists makes the send transaction roll back when the
// lookup under the counter lock finds the message already stored.
var errInboxMessageExists = errors.New("inbox message already stored")

// existingInboxMessage reports the id of the message already stored for
// the recipient and payload uuid in lookup, if any. One with a different
// payload is ErrInboxMessageConflict.
func existingInboxMessage(
	ctx context.Context, q *postgres.Queries,
	lookup postgres.GetInboxMessageForRecipientParams,
) (int64, bool, error) {
	row, err := q.GetInboxMessageForRecipient(ctx, lookup)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}

	if err != nil {
		return 0, false, fmt.Errorf("look up inbox message by uuid: %w", err)
	}

	if !row.SamePayload {
		return 0, false, ErrInboxMessageConflict
	}

	return row.ID, true, nil
}

// GetInboxMessage implements [InboxStore]. It returns the message with the
// id if it is addressed to one of the reader's owners, with the reader's
// read state. A message the reader hid, or none at all, is
// ErrInboxMessageNotFound.
func (s *PGStore) GetInboxMessage(
	ctx context.Context, reader InboxReader, id int64,
) (InboxMessage, error) {
	row, err := s.q.GetInboxMessageForReader(ctx, postgres.GetInboxMessageForReaderParams{
		Subject: reader.Subject,
		ID:      id,
		Owners:  reader.Owners,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return InboxMessage{}, ErrInboxMessageNotFound
	}

	if err != nil {
		return InboxMessage{}, fmt.Errorf("get inbox message: %w", err)
	}

	return InboxMessage{
		ID:        row.ID,
		UUID:      row.UUID,
		Recipient: row.Recipient,
		Created:   row.Created.Time,
		CreatedBy: row.CreatedBy,
		IsRead:    row.IsRead,
		Payload:   row.Payload,
	}, nil
}

// ListInboxMessages implements [InboxStore]. It lists the messages
// addressed to the reader's owners with an id below beforeID, or from the
// newest when beforeID is zero, newest first, leaving out what the reader
// hid.
func (s *PGStore) ListInboxMessages(
	ctx context.Context, reader InboxReader, beforeID int64, size int64,
) ([]InboxMessage, error) {
	rows, err := s.q.ListInboxMessages(ctx, postgres.ListInboxMessagesParams{
		Subject:  reader.Subject,
		Owners:   reader.Owners,
		BeforeID: beforeID,
		Limit:    size,
	})
	if err != nil {
		return nil, fmt.Errorf("list inbox messages: %w", err)
	}

	res := make([]InboxMessage, len(rows))

	for i, r := range rows {
		res[i] = InboxMessage{
			ID:        r.ID,
			UUID:      r.UUID,
			Recipient: r.Recipient,
			Created:   r.Created.Time,
			CreatedBy: r.CreatedBy,
			IsRead:    r.IsRead,
			Payload:   r.Payload,
		}
	}

	return res, nil
}

// SetInboxReadState implements [InboxStore]. It sets the reading subject's
// read state on the message with the id, and reports whether the state
// changed. Setting the state the message already has changes nothing, and
// unread is what a message without a state row already is, so that writes
// no state row either. A message that is not addressed to one of the
// reader's owners, or that the reader hid, is ErrInboxMessageNotFound.
//
// When the state changed it writes a read or unread feed row under the
// reader's subject, taking the subject's sequence row after the state row.
func (s *PGStore) SetInboxReadState(
	ctx context.Context, reader InboxReader, id int64,
	isRead bool, updated time.Time,
) (bool, error) {
	kind := InboxEventKindUnread
	if isRead {
		kind = InboxEventKindRead
	}

	var (
		changed bool
		written int
	)

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		messageUUID, hidden, err := readerInboxMessage(ctx, q, reader, id)
		if err != nil {
			return err
		}

		if hidden {
			return ErrInboxMessageNotFound
		}

		_, err = q.SetInboxReadState(ctx, postgres.SetInboxReadStateParams{
			MessageID: id,
			Subject:   reader.Subject,
			IsRead:    isRead,
			Updated:   pg.Time(updated),
		})

		changed, err = stateChanged(err)
		if err != nil {
			return fmt.Errorf("set inbox read state: %w", err)
		}

		if !changed {
			return nil
		}

		written, err = writeInboxEvent(ctx, q, reader.Subject,
			kind, id, messageUUID, reader.Subject)

		return err
	})
	if err != nil {
		return false, err
	}

	s.countNotifications(NotificationFamilyInbox, written)

	return changed, nil
}

// HideInboxMessage implements [InboxStore]. It hides the message with the
// id for the reading subject only, and reports whether it was visible to
// them until now; the message stays for every other reader. Hiding a
// hidden message changes nothing. A message that is not addressed to one
// of the reader's owners is ErrInboxMessageNotFound.
//
// When the message was visible until now it writes a hidden feed row under
// the reader's subject, taking the subject's sequence row after the state
// row.
func (s *PGStore) HideInboxMessage(
	ctx context.Context, reader InboxReader, id int64,
	updated time.Time,
) (bool, error) {
	var (
		changed bool
		written int
	)

	err := pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		messageUUID, _, err := readerInboxMessage(ctx, q, reader, id)
		if err != nil {
			return err
		}

		_, err = q.HideInboxMessage(ctx, postgres.HideInboxMessageParams{
			MessageID: id,
			Subject:   reader.Subject,
			Updated:   pg.Time(updated),
		})

		changed, err = stateChanged(err)
		if err != nil {
			return fmt.Errorf("hide inbox message: %w", err)
		}

		if !changed {
			return nil
		}

		written, err = writeInboxEvent(ctx, q, reader.Subject,
			InboxEventKindHidden, id, messageUUID, reader.Subject)

		return err
	})
	if err != nil {
		return false, err
	}

	s.countNotifications(NotificationFamilyInbox, written)

	return changed, nil
}

// readerInboxMessage returns the payload uuid of the message with the id,
// which its feed rows are about, and whether the reader hid it. A message
// not addressed to one of the reader's owners is ErrInboxMessageNotFound: a
// reader must not learn whether an id exists in somebody else's inbox.
func readerInboxMessage(
	ctx context.Context, q *postgres.Queries,
	reader InboxReader, id int64,
) (uuid.UUID, bool, error) {
	row, err := q.GetInboxMessageUUIDAndHiddenForReader(ctx,
		postgres.GetInboxMessageUUIDAndHiddenForReaderParams{
			Subject: reader.Subject,
			ID:      id,
			Owners:  reader.Owners,
		})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, ErrInboxMessageNotFound
	}

	if err != nil {
		return uuid.Nil, false, fmt.Errorf("look up inbox message: %w", err)
	}

	return row.UUID, row.Hidden, nil
}

// stateChanged interprets the error of a state write that returns a row
// only when it changed something: no row is no change. A write that fails
// on the message foreign key lost a race with the retention sweep, and to
// the caller the message is simply gone.
func stateChanged(err error) (bool, error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case pg.IsConstraintError(err, inboxMessageStateFK):
		return false, ErrInboxMessageNotFound
	case err != nil:
		return false, err
	}

	return true, nil
}
