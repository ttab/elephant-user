package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	newsdoc_rpc "github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/newsdoc"
	"github.com/ttab/revisor"
)

// reverseDomainLabelPattern is one label of the elephant client's plugin
// id rule: lowercase ASCII that starts with a letter and may contain digits
// and hyphens.
var reverseDomainLabelPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

const (
	// kindMinLabels is how many labels a kind has at least, as in
	// "com.example.review".
	kindMinLabels = 3
	// kindPrefixMinLabels is how many labels a subscription's kind
	// prefix has at least, as in "se.tt".
	kindPrefixMinLabels = 2
)

// checkReverseDomainNotation checks that a name is in reverse domain
// notation with at least minLabels labels joined by single dots, such as
// "se.ecms.user.comments.factcheck". It checks the shape only, never a
// prefix or a length. The error reads as the continuation of the
// argument's name.
func checkReverseDomainNotation(name string, minLabels int) error {
	labels := strings.Split(name, ".")

	valid := len(labels) >= minLabels

	for _, label := range labels {
		if !reverseDomainLabelPattern.MatchString(label) {
			valid = false
		}
	}

	if !valid {
		return fmt.Errorf(
			"%q is not in reverse domain notation: lowercase labels "+
				"that start with a letter, at least %d joined by dots",
			name, minLabels)
	}

	return nil
}

// parseUUID parses a required uuid argument.
func parseUUID(argument string, value string) (uuid.UUID, error) {
	if value == "" {
		return uuid.Nil, rpc.RequiredArgument(argument)
	}

	id, err := uuid.Parse(value)
	if err != nil {
		return uuid.Nil, rpc.InvalidArgument(argument, err.Error())
	}

	return id, nil
}

// waitEndedError maps the end of a long-poll wait to the RPC code the
// caller expects: deadline_exceeded when the deadline they set ran out,
// canceled when they went away.
func waitEndedError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return rpc.Errorf(connect.CodeDeadlineExceeded,
			"the deadline for the call was exceeded")
	}

	return rpc.Errorf(connect.CodeCanceled, "context cancelled")
}

type DocumentValidator interface {
	ValidateDocument(
		ctx context.Context, usage postgres.SchemaUsage,
		document *newsdoc.Document,
	) ([]revisor.ValidationResult, error)
}

// validationError builds the invalid_argument error for a document that
// failed validation: the first result in the message, the count and every
// result as metadata.
func validationError(validationResult []revisor.ValidationResult) error {
	err := rpc.Errorf(connect.CodeInvalidArgument,
		"the document had %d validation errors, the first one is: %v",
		len(validationResult), validationResult[0].String())

	err = rpc.WithMeta(err, "err_count",
		strconv.Itoa(len(validationResult)))

	for i := range validationResult {
		err = rpc.WithMeta(err, strconv.Itoa(i),
			validationResult[i].String())
	}

	return err
}

// unmarshalDocument decodes a stored NewsDoc payload into the RPC document.
func unmarshalDocument(raw json.RawMessage) (*newsdoc_rpc.Document, error) {
	var doc newsdoc_rpc.Document

	err := json.Unmarshal(raw, &doc)
	if err != nil {
		return nil, fmt.Errorf("unmarshal payload: %w", err)
	}

	return &doc, nil
}

const (
	// pollDefaultSize is how many items a poll or list returns when the
	// request does not say.
	pollDefaultSize = 10
	// pollMaxSize caps what a poll or list returns in one response. A
	// request over the cap is served the cap, as the repository's
	// eventlog does.
	pollMaxSize = 100
)

// clampSize applies the default and the ceiling to a requested page size.
func clampSize(size int64) int64 {
	if size <= 0 {
		return pollDefaultSize
	}

	return min(size, pollMaxSize)
}
