package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-api/elephant/user/v1/userv1connect"
	newsdoc_rpc "github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/rpc"
)

// InboxStore is the storage the InboxService handlers need.
type InboxStore interface {
	SendInboxMessage(
		ctx context.Context, message InboxMessage,
	) (int64, error)
	GetInboxMessage(
		ctx context.Context, reader InboxReader, id int64,
	) (InboxMessage, error)
	ListInboxMessages(
		ctx context.Context, reader InboxReader,
		beforeID int64, size int64,
	) ([]InboxMessage, error)
	SetInboxReadState(
		ctx context.Context, reader InboxReader, id int64,
		isRead bool, updated time.Time,
	) (changed bool, err error)
	HideInboxMessage(
		ctx context.Context, reader InboxReader, id int64,
		updated time.Time,
	) (changed bool, err error)
}

// InboxService implements the InboxService RPCs. Every RPC needs the user
// scope; sending to a unit or an org also needs doc_admin and membership.
// It is served on Connect only.
type InboxService struct {
	store     InboxStore
	validator DocumentValidator
}

// NewInboxService creates the service.
func NewInboxService(
	store InboxStore, validator DocumentValidator,
) *InboxService {
	return &InboxService{
		store:     store,
		validator: validator,
	}
}

// Interface guard.
var _ userv1connect.InboxServiceHandler = &InboxService{}

// inboxReader is the caller as an inbox reader: everything addressed to
// their sub, org or units is theirs to read, under their own read state.
func inboxReader(auth *elephantine.AuthInfo) InboxReader {
	return InboxReader{
		Owners:  getAllOwners(auth),
		Subject: auth.Claims.Subject,
	}
}

// isGroupRecipient reports whether an inbox recipient is a unit or an org
// rather than a user. Anything that is not a unit or an org follows the
// user model, service subjects included.
func isGroupRecipient(recipient string) bool {
	return strings.HasPrefix(recipient, unitURIPrefix) ||
		strings.HasPrefix(recipient, orgURIPrefix)
}

// SendMessage implements [userv1connect.InboxServiceHandler].
func (s *InboxService) SendMessage(
	ctx context.Context, req *connect.Request[userv1.SendMessageRequest],
) (*connect.Response[userv1.SendMessageResponse], error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	recipient := req.Msg.Recipient

	if recipient == "" {
		return nil, rpc.RequiredArgument("recipient")
	}

	// Only a recipient that readers can bring as a claim, and that the
	// feed can carry as a key, can ever be listed or notified.
	if !isFeedKey(recipient) {
		return nil, rpc.InvalidArgumentf("recipient",
			"%q is not a user, unit or org uri", recipient)
	}

	// A unit or org recipient follows the shared-write rule for settings
	// documents: the doc_admin scope and membership of the target.
	if isGroupRecipient(recipient) {
		if !auth.Claims.HasScope(ScopeDocAdmin) {
			return nil, rpc.PermissionDeniedf(
				"only admins can send messages to a unit or org")
		}

		if !isAllowedOwner(auth, recipient) {
			return nil, rpc.PermissionDeniedf(
				"not allowed to send messages to %q", recipient)
		}
	}

	if req.Msg.Payload == nil {
		return nil, rpc.RequiredArgument("payload")
	}

	doc := newsdoc_rpc.DocumentFromRPC(req.Msg.Payload)

	validationResult, err := s.validator.ValidateDocument(
		ctx, postgres.SchemaUsageInbox, &doc)
	if err != nil {
		return nil, rpc.Internalf("validate newsdoc payload: %w", err)
	}

	if len(validationResult) > 0 {
		return nil, validationError(validationResult)
	}

	// The validator has already required a well-formed uuid; this parse
	// is what the store needs and a guard against that ever changing.
	docUUID, err := parseUUID("payload.uuid", req.Msg.Payload.Uuid)
	if err != nil {
		return nil, err
	}

	payload, err := json.Marshal(req.Msg.Payload)
	if err != nil {
		return nil, rpc.Internalf("marshal message payload: %w", err)
	}

	id, err := s.store.SendInboxMessage(ctx, InboxMessage{
		UUID:      docUUID,
		Recipient: recipient,
		Created:   time.Now(),
		CreatedBy: auth.Claims.Subject,
		Payload:   payload,
	})
	if errors.Is(err, ErrInboxMessageConflict) {
		return nil, rpc.AlreadyExists(fmt.Sprintf(
			"a different message with uuid %s already exists for %q",
			docUUID, recipient))
	}

	if err != nil {
		return nil, rpc.Internalf("send inbox message: %w", err)
	}

	return connect.NewResponse(&userv1.SendMessageResponse{
		Uuid: docUUID.String(),
		Id:   id,
	}), nil
}

// GetMessage implements [userv1connect.InboxServiceHandler].
func (s *InboxService) GetMessage(
	ctx context.Context, req *connect.Request[userv1.GetMessageRequest],
) (*connect.Response[userv1.GetMessageResponse], error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	if req.Msg.Id <= 0 {
		return nil, rpc.InvalidArgument("id", "must be positive")
	}

	msg, err := s.store.GetInboxMessage(ctx, inboxReader(auth), req.Msg.Id)
	if errors.Is(err, ErrInboxMessageNotFound) {
		return nil, rpc.NotFound("no such inbox message")
	}

	if err != nil {
		return nil, rpc.Internalf("get inbox message: %w", err)
	}

	m, err := inboxMessageToRPC(msg)
	if err != nil {
		return nil, rpc.Internalf("get inbox message: %w", err)
	}

	return connect.NewResponse(&userv1.GetMessageResponse{
		Message: m,
	}), nil
}

// ListMessages implements [userv1connect.InboxServiceHandler].
func (s *InboxService) ListMessages(
	ctx context.Context, req *connect.Request[userv1.ListMessagesRequest],
) (*connect.Response[userv1.ListMessagesResponse], error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	if req.Msg.BeforeId < 0 {
		return nil, rpc.InvalidArgument("before_id",
			"cannot be negative")
	}

	msgs, err := s.store.ListInboxMessages(
		ctx, inboxReader(auth), req.Msg.BeforeId, clampSize(req.Msg.Size),
	)
	if err != nil {
		return nil, rpc.Internalf("list inbox messages: %w", err)
	}

	res := userv1.ListMessagesResponse{
		Messages: make([]*userv1.InboxMessage, 0, len(msgs)),
	}

	for i := range msgs {
		m, err := inboxMessageToRPC(msgs[i])
		if err != nil {
			return nil, rpc.Internalf("list inbox messages: %w", err)
		}

		res.Messages = append(res.Messages, m)
	}

	return connect.NewResponse(&res), nil
}

// SetReadState implements [userv1connect.InboxServiceHandler].
func (s *InboxService) SetReadState(
	ctx context.Context, req *connect.Request[userv1.SetReadStateRequest],
) (*connect.Response[userv1.SetReadStateResponse], error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	if req.Msg.Id <= 0 {
		return nil, rpc.InvalidArgument("id", "must be positive")
	}

	_, err = s.store.SetInboxReadState(
		ctx, inboxReader(auth), req.Msg.Id, req.Msg.IsRead, time.Now(),
	)
	if errors.Is(err, ErrInboxMessageNotFound) {
		return nil, rpc.NotFound("no such inbox message")
	}

	if err != nil {
		return nil, rpc.Internalf("set inbox read state: %w", err)
	}

	return connect.NewResponse(&userv1.SetReadStateResponse{}), nil
}

// HideMessage implements [userv1connect.InboxServiceHandler].
func (s *InboxService) HideMessage(
	ctx context.Context, req *connect.Request[userv1.HideMessageRequest],
) (*connect.Response[userv1.HideMessageResponse], error) {
	auth, err := rpc.RequireAnyScope(ctx, ScopeUser)
	if err != nil {
		return nil, err
	}

	if req.Msg.Id <= 0 {
		return nil, rpc.InvalidArgument("id", "must be positive")
	}

	_, err = s.store.HideInboxMessage(
		ctx, inboxReader(auth), req.Msg.Id, time.Now(),
	)
	if errors.Is(err, ErrInboxMessageNotFound) {
		return nil, rpc.NotFound("no such inbox message")
	}

	if err != nil {
		return nil, rpc.Internalf("hide inbox message: %w", err)
	}

	return connect.NewResponse(&userv1.HideMessageResponse{}), nil
}

// inboxMessageToRPC maps a stored inbox message to its RPC shape, with
// the reading subject's read state.
func inboxMessageToRPC(msg InboxMessage) (*userv1.InboxMessage, error) {
	payload, err := unmarshalDocument(msg.Payload)
	if err != nil {
		return nil, err
	}

	return &userv1.InboxMessage{
		Recipient: msg.Recipient,
		Id:        msg.ID,
		Created:   msg.Created.Format(time.RFC3339),
		CreatedBy: msg.CreatedBy,
		IsRead:    msg.IsRead,
		Payload:   payload,
	}, nil
}
