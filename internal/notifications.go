package internal

import (
	"bytes"
	"cmp"
	"errors"
	"time"

	"github.com/google/uuid"
)

// DefaultSubscriptionTTL is how long a subscription lives when the
// subscriber gives no lifetime of its own.
const DefaultSubscriptionTTL = 24 * time.Hour

// DefaultThreadSubscriptionTTL is how long a thread subscription made by a
// comment write lives: 14 days from the subject's latest post, edit or
// mention in the thread.
const DefaultThreadSubscriptionTTL = 14 * 24 * time.Hour

// DefaultNotificationRetention is how long the cleaner keeps feed rows: six
// months, like the inbox.
const DefaultNotificationRetention = 180 * 24 * time.Hour

// ErrInvalidSubscriptionLifetime is returned for a subscription item that
// gives more than one of a TTL, an until time and the permanent flag, or a
// TTL that is not positive.
var ErrInvalidSubscriptionLifetime = errors.New(
	"a subscription takes at most one of a positive ttl, an until time and permanent")

// NotificationFamily is the part of the system an event comes from. It
// labels the feed metrics and is never stored.
type NotificationFamily string

const (
	NotificationFamilyIngest   NotificationFamily = "ingest"
	NotificationFamilyComments NotificationFamily = "comments"
	NotificationFamilySettings NotificationFamily = "settings"
	NotificationFamilyInbox    NotificationFamily = "inbox"
	NotificationFamilyMessages NotificationFamily = "messages"
)

// Notification is one feed row: an event under one key, a user, unit or
// org uri. Key and ID identify the row, and ids are commit-ordered within
// the key. EventUUID identifies the event, which can have rows under
// several keys. Everything but Meta is a reference, never a body.
type Notification struct {
	Key          string
	ID           int64
	Kind         string
	DocumentUUID uuid.UUID
	DocumentType string
	Refs         []NotificationReference
	Actor        string
	EventUUID    uuid.UUID
	Created      time.Time
	Meta         map[string]string
}

// NotificationReference is something else an event refers to, such as a
// thread, a comment or an assignment. UUID is the referenced entity's uuid,
// and every ref has one. URI is set when the ref points at a person, today
// a mentioned user: then UUID is derived from it with referenceUUIDForURI,
// and a reader recognises a mention of itself by its own uri.
type NotificationReference struct {
	Rel  string    `json:"rel"`
	UUID uuid.UUID `json:"uuid"`
	Type string    `json:"type,omitempty"`
	URI  string    `json:"uri,omitempty"`
}

// NotificationSourceEvent is the event a producer hands to the fan-out,
// which writes it as one row per key. Family says which producer it is.
// Meta is producer-supplied facts for display.
type NotificationSourceEvent struct {
	Family       NotificationFamily
	Kind         string
	DocumentUUID uuid.UUID
	DocumentType string
	Refs         []NotificationReference
	Actor        string
	EventUUID    uuid.UUID
	Meta         map[string]string
}

// NotificationEvent announces a feed row on the notification_update
// channel. It is a wakeup: readers re-read the row by key and id.
type NotificationEvent struct {
	Key string `json:"key"`
	ID  int64  `json:"id"`
}

// SubscriptionItem asks for a subscription to a document. At most one of
// TTL, Until and Permanent is given; none means the store's default TTL.
// KindPrefix, RefUUID and DocOnly narrow it, see Subscription; their zero
// values ask for every event on the document.
type SubscriptionItem struct {
	DocumentUUID uuid.UUID
	KindPrefix   string
	RefUUID      uuid.UUID
	DocOnly      bool
	TTL          time.Duration
	Until        *time.Time
	Permanent    bool
}

// Subscription is a subject's interest in a document: matching document
// events become rows under the subject's key while it lives. Expires is nil
// for a permanent subscription.
//
// A subscription is identified by all of Subject, DocumentUUID, KindPrefix,
// RefUUID and DocOnly, and the last three narrow what it matches. An empty
// KindPrefix matches every kind, else an event whose kind is the prefix or
// starts with the prefix followed by a dot. A nil RefUUID matches every
// event, else an event with the uuid among its refs. DocOnly matches only
// events without refs. The zero values together match every event on the
// document, the broad subscription.
type Subscription struct {
	Subject      string
	DocumentUUID uuid.UUID
	KindPrefix   string
	RefUUID      uuid.UUID
	DocOnly      bool
	Expires      *time.Time
}

// SubscriptionKey identifies one of a subject's subscriptions.
type SubscriptionKey struct {
	DocumentUUID uuid.UUID
	KindPrefix   string
	RefUUID      uuid.UUID
	DocOnly      bool
}

// Key returns what identifies the subscription for its subject.
func (s Subscription) Key() SubscriptionKey {
	return SubscriptionKey{
		DocumentUUID: s.DocumentUUID,
		KindPrefix:   s.KindPrefix,
		RefUUID:      s.RefUUID,
		DocOnly:      s.DocOnly,
	}
}

// compareSubscriptionKeys orders keys by document uuid, kind prefix, ref
// uuid and doc only, false first. The store upserts in this order, so that
// two subscribes of one subject lock their rows in the same order.
func compareSubscriptionKeys(a, b SubscriptionKey) int {
	return cmp.Or(
		bytes.Compare(a.DocumentUUID[:], b.DocumentUUID[:]),
		cmp.Compare(a.KindPrefix, b.KindPrefix),
		bytes.Compare(a.RefUUID[:], b.RefUUID[:]),
		compareBools(a.DocOnly, b.DocOnly),
	)
}

func compareBools(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	default:
		return -1
	}
}
