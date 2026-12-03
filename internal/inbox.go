package internal

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrInboxMessageConflict is returned when a message with the same payload
// uuid is already stored for the recipient but with a different payload.
var ErrInboxMessageConflict = errors.New(
	"a different message with that uuid already exists for the recipient")

// ErrInboxMessageNotFound is returned when no inbox message with the given
// id is addressed to any of the reader's owners.
var ErrInboxMessageNotFound = errors.New("inbox message not found")

// InboxDocumentType is the document type of an inbox message, the
// document type of every inbox feed row.
const InboxDocumentType = "core/inbox-message"

// Kinds of the feed rows inbox writes produce. A send writes received under
// the recipient's key; a read-state change or a hide writes read, unread or
// hidden under the reader's own subject. Each is about the message uuid,
// with no refs and the message id in its meta under InboxEventMetaID, and
// is written only when the write changed something.
const (
	InboxEventKindReceived = "se.ecms.user.inbox.received"
	InboxEventKindRead     = "se.ecms.user.inbox.read"
	InboxEventKindUnread   = "se.ecms.user.inbox.unread"
	InboxEventKindHidden   = "se.ecms.user.inbox.hidden"
)

// InboxEventMetaID is the meta key of an inbox feed row that carries the
// message id, as a decimal string, for the client to get the message by.
const InboxEventMetaID = "id"

// InboxReader identifies who is reading the inbox: the owners the caller's
// claims match (sub, org, units), which decide what is addressed to them,
// and the subject their read state is kept under.
type InboxReader struct {
	Owners  []string
	Subject string
}

// InboxMessage is an inbox message as the store holds it. ID names the
// message; UUID is the payload document's uuid, which makes a send
// idempotent per recipient. Payload is the JSON encoded document, opaque to
// the store. IsRead is the reading subject's state when the message was
// read from the store, false on insert.
type InboxMessage struct {
	ID        int64
	UUID      uuid.UUID
	Recipient string
	Created   time.Time
	CreatedBy string
	IsRead    bool
	Payload   json.RawMessage
}
