package internal

import (
	"context"
	"errors"
	"fmt"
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

	err = pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		// The counter is the first and only lock this transaction
		// takes. It serialises every inbox send, so the uuid check
		// below cannot race another send of the same document, and
		// the transaction locks no data row that a writer holding the
		// counter could be waiting on. Unlike the eventlog counter it
		// therefore need not come last.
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

		return nil
	})
	if errors.Is(err, errInboxMessageExists) {
		return id, nil
	}

	if err != nil {
		return 0, err
	}

	return id, nil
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
// uuid among those addressed to the reader's owners, with the reader's read
// state. A uuid sent to two of the owners is two messages; the newest is
// returned. A message the reader hid, or none at all, is
// ErrInboxMessageNotFound.
func (s *PGStore) GetInboxMessage(
	ctx context.Context, reader InboxReader, messageUUID uuid.UUID,
) (InboxMessage, error) {
	row, err := s.q.GetInboxMessageForReader(ctx, postgres.GetInboxMessageForReaderParams{
		Subject: reader.Subject,
		UUID:    messageUUID,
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
// read state on every message with the uuid addressed to one of the
// reader's owners; there is one per recipient the uuid was sent to. None is
// ErrInboxMessageNotFound.
func (s *PGStore) SetInboxReadState(
	ctx context.Context, reader InboxReader, messageUUID uuid.UUID,
	isRead bool, updated time.Time,
) error {
	return pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		ids, err := readableInboxMessageIDs(ctx, q, reader, messageUUID)
		if err != nil {
			return err
		}

		err = q.SetInboxReadState(ctx, postgres.SetInboxReadStateParams{
			MessageIds: ids,
			Subject:    reader.Subject,
			IsRead:     isRead,
			Updated:    pg.Time(updated),
		})
		if pg.IsConstraintError(err, inboxMessageStateFK) {
			// The cleaner removed a message between the lookup
			// and the write; to the caller it is simply gone.
			return ErrInboxMessageNotFound
		}

		if err != nil {
			return fmt.Errorf("set inbox read state: %w", err)
		}

		return nil
	})
}

// HideInboxMessage implements [InboxStore]. It hides every message with
// the uuid addressed to one of the reader's owners, for the reading subject
// only; the messages stay for every other reader. None is
// ErrInboxMessageNotFound.
func (s *PGStore) HideInboxMessage(
	ctx context.Context, reader InboxReader, messageUUID uuid.UUID,
	updated time.Time,
) error {
	return pg.WithTX(ctx, s.dbpool, func(tx pgx.Tx) error {
		q := postgres.New(tx)

		ids, err := readableInboxMessageIDs(ctx, q, reader, messageUUID)
		if err != nil {
			return err
		}

		err = q.HideInboxMessage(ctx, postgres.HideInboxMessageParams{
			MessageIds: ids,
			Subject:    reader.Subject,
			Updated:    pg.Time(updated),
		})
		if pg.IsConstraintError(err, inboxMessageStateFK) {
			return ErrInboxMessageNotFound
		}

		if err != nil {
			return fmt.Errorf("hide inbox message: %w", err)
		}

		return nil
	})
}

// readableInboxMessageIDs resolves a message uuid to the ids of the
// messages with that uuid addressed to one of the reader's owners, hidden
// ones included. None is ErrInboxMessageNotFound: a reader must not learn
// whether a uuid exists in somebody else's inbox.
func readableInboxMessageIDs(
	ctx context.Context, q *postgres.Queries,
	reader InboxReader, messageUUID uuid.UUID,
) ([]int64, error) {
	ids, err := q.ListInboxMessageIDsForReader(ctx, postgres.ListInboxMessageIDsForReaderParams{
		UUID:   messageUUID,
		Owners: reader.Owners,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve inbox message: %w", err)
	}

	if len(ids) == 0 {
		return nil, ErrInboxMessageNotFound
	}

	return ids, nil
}
