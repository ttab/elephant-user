package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	userv1 "github.com/ttab/elephant-api/elephant/user/v1"
	"github.com/ttab/elephant-api/elephant/user/v1/userv1connect"
	"github.com/ttab/elephant-user/postgres"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/revisor"
)

const (
	ScopeSchemaAdmin = "schema_admin"
	ScopeSchemaRead  = "schema_read"
)

// ConfigurationStore is the storage interface used by the
// configuration service.
type ConfigurationStore interface {
	RegisterConfigGeneration(
		ctx context.Context, description string,
		schemas []ConfigSchema, activate bool,
	) (*ConfigGeneration, error)
	ActivateConfigGeneration(
		ctx context.Context, id int64,
	) (*ConfigGeneration, error)
	GetActiveConfigGeneration(ctx context.Context) (*ConfigGeneration, error)
	GetActiveConfigGenerationID(ctx context.Context) (int64, error)
	ListConfigGenerations(
		ctx context.Context, before int64, pageSize int64,
	) ([]*ConfigGeneration, error)
	GetSchema(
		ctx context.Context, name string, version string,
	) (*ConfigSchema, error)
	GetDeprecations(ctx context.Context) ([]Deprecation, error)
	UpdateDeprecation(ctx context.Context, deprecation Deprecation) error
	OnSchemaUpdate(ctx context.Context, ch chan SchemaEvent)
}

// ConfigurationService implements the ConfigurationService RPCs. It is
// served on Connect only.
type ConfigurationService struct {
	logger *slog.Logger
	store  ConfigurationStore
}

// Interface guard.
var _ userv1connect.ConfigurationServiceHandler = &ConfigurationService{}

func NewConfigurationService(
	logger *slog.Logger, store ConfigurationStore,
) *ConfigurationService {
	return &ConfigurationService{
		logger: logger,
		store:  store,
	}
}

// RegisterConfigGeneration implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) RegisterConfigGeneration(
	ctx context.Context, req *connect.Request[userv1.RegisterConfigGenerationRequest],
) (*connect.Response[userv1.RegisterConfigGenerationResponse], error) {
	_, err := rpc.RequireAnyScope(ctx, ScopeSchemaAdmin)
	if err != nil {
		return nil, err
	}

	if len(req.Msg.Schemas) == 0 {
		return nil, rpc.RequiredArgument("schemas")
	}

	schemas := make([]ConfigSchema, len(req.Msg.Schemas))
	seen := make(map[string]bool, len(req.Msg.Schemas))

	// Constraint sets grouped by usage for the validator dry-run.
	grouped := make(map[postgres.SchemaUsage][]revisor.ConstraintSet)

	for i, schema := range req.Msg.Schemas {
		if schema.Name == "" {
			return nil, rpc.RequiredArgument(
				fmt.Sprintf("schemas.%d.name", i))
		}

		if schema.Version == "" {
			return nil, rpc.RequiredArgument(
				fmt.Sprintf("schemas.%d.version", i))
		}

		if seen[schema.Name] {
			return nil, rpc.InvalidArgumentf(
				fmt.Sprintf("schemas.%d.name", i),
				"%q is listed twice", schema.Name)
		}

		seen[schema.Name] = true

		usage, err := schemaUsageFromRPC(schema.Usage)
		if err != nil {
			return nil, rpc.InvalidArgumentf(
				fmt.Sprintf("schemas.%d.usage", i),
				"of %s@%s: %w", schema.Name, schema.Version, err)
		}

		cs, err := s.resolveConstraintSet(ctx, i, schema)
		if err != nil {
			return nil, err
		}

		grouped[usage] = append(grouped[usage], cs)

		schemas[i] = ConfigSchema{
			Name:    schema.Name,
			Version: schema.Version,
			Spec:    []byte(schema.Spec),
			Usage:   usage,
		}
	}

	// Dry-run the validators before persisting anything: activating
	// a generation that can't build a validator would make every
	// subsequent schema reload fail.
	for usage, sets := range grouped {
		_, err := revisor.NewValidator(sets...)
		if err != nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument,
				"the schemas for usage %q cannot form a valid constraint set: %w",
				usage, err)
		}
	}

	gen, err := s.store.RegisterConfigGeneration(
		ctx, req.Msg.Description, schemas, req.Msg.Activate)
	if errors.Is(err, ErrSchemaMismatch) || errors.Is(err, ErrSchemaSpecMissing) {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
	} else if err != nil {
		return nil, rpc.Internalf("register generation: %w", err)
	}

	return connect.NewResponse(&userv1.RegisterConfigGenerationResponse{
		Generation: configGenerationToRPC(gen),
	}), nil
}

// resolveConstraintSet decodes the supplied schema spec, or loads the
// stored spec when none is supplied. The index names the request field
// in argument errors.
func (s *ConfigurationService) resolveConstraintSet(
	ctx context.Context, i int, schema *userv1.ConfigGenerationSchema,
) (revisor.ConstraintSet, error) {
	var cs revisor.ConstraintSet

	argument := fmt.Sprintf("schemas.%d.spec", i)

	if schema.Spec != "" {
		dec := json.NewDecoder(bytes.NewReader([]byte(schema.Spec)))

		dec.DisallowUnknownFields()

		err := dec.Decode(&cs)
		if err != nil {
			return cs, rpc.InvalidArgumentf(argument,
				"of %s@%s is not a valid constraint set: %w",
				schema.Name, schema.Version, err)
		}

		return cs, nil
	}

	stored, err := s.store.GetSchema(ctx, schema.Name, schema.Version)
	if errors.Is(err, ErrSchemaNotFound) {
		return cs, rpc.InvalidArgumentf(argument,
			"is required, %s@%s is not stored",
			schema.Name, schema.Version)
	} else if err != nil {
		return cs, rpc.Internalf("get stored schema: %w", err)
	}

	err = json.Unmarshal(stored.Spec, &cs)
	if err != nil {
		return cs, rpc.Internalf(
			"decode stored schema %s@%s: %w",
			schema.Name, schema.Version, err)
	}

	return cs, nil
}

// ActivateConfigGeneration implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) ActivateConfigGeneration(
	ctx context.Context, req *connect.Request[userv1.ActivateConfigGenerationRequest],
) (*connect.Response[userv1.ActivateConfigGenerationResponse], error) {
	_, err := rpc.RequireAnyScope(ctx, ScopeSchemaAdmin)
	if err != nil {
		return nil, err
	}

	if req.Msg.Id < 1 {
		return nil, rpc.RequiredArgument("id")
	}

	gen, err := s.store.ActivateConfigGeneration(ctx, req.Msg.Id)
	if errors.Is(err, ErrGenerationNotFound) {
		return nil, rpc.NotFound("no such generation")
	} else if err != nil {
		return nil, rpc.Internalf("activate generation: %w", err)
	}

	return connect.NewResponse(&userv1.ActivateConfigGenerationResponse{
		Generation: configGenerationToRPC(gen),
	}), nil
}

// GetActiveConfigGeneration implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) GetActiveConfigGeneration(
	ctx context.Context, req *connect.Request[userv1.GetActiveConfigGenerationRequest],
) (*connect.Response[userv1.GetActiveConfigGenerationResponse], error) {
	_, err := rpc.RequireAnyScope(ctx,
		ScopeSchemaAdmin, ScopeSchemaRead)
	if err != nil {
		return nil, err
	}

	changed, err := s.waitForGenerationChange(
		ctx, req.Msg.KnownId, req.Msg.WaitSeconds)
	if err != nil {
		if ctx.Err() != nil {
			return nil, waitEndedError(ctx)
		}

		return nil, rpc.Internalf(
			"wait for generation change: %w", err)
	}

	if !changed && req.Msg.OnlyChanged {
		return connect.NewResponse(&userv1.GetActiveConfigGenerationResponse{
			Unchanged: true,
		}), nil
	}

	gen, err := s.store.GetActiveConfigGeneration(ctx)
	if err != nil {
		return nil, rpc.Internalf("get active generation: %w", err)
	}

	if gen == nil {
		return connect.NewResponse(&userv1.GetActiveConfigGenerationResponse{}), nil
	}

	return connect.NewResponse(&userv1.GetActiveConfigGenerationResponse{
		Generation: configGenerationToRPC(gen),
	}), nil
}

func (s *ConfigurationService) waitForGenerationChange(
	ctx context.Context, knownID int64, waitSeconds int64,
) (bool, error) {
	if waitSeconds <= 0 || waitSeconds > 10 {
		waitSeconds = 10
	}

	timeout := time.Duration(waitSeconds) * time.Second

	ch := make(chan SchemaEvent, 1)

	s.store.OnSchemaUpdate(ctx, ch)

	for {
		currentID, err := s.store.GetActiveConfigGenerationID(ctx)
		if err != nil {
			return false, fmt.Errorf(
				"read active generation id: %w", err)
		}

		if currentID != knownID {
			return true, nil
		}

		select {
		case <-ch:
		case <-time.After(timeout):
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// ListConfigGenerations implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) ListConfigGenerations(
	ctx context.Context, req *connect.Request[userv1.ListConfigGenerationsRequest],
) (*connect.Response[userv1.ListConfigGenerationsResponse], error) {
	_, err := rpc.RequireAnyScope(ctx,
		ScopeSchemaAdmin, ScopeSchemaRead)
	if err != nil {
		return nil, err
	}

	pageSize := req.Msg.PageSize

	if pageSize <= 0 {
		pageSize = 50
	}

	if pageSize > 200 {
		pageSize = 200
	}

	generations, err := s.store.ListConfigGenerations(ctx, req.Msg.Before, pageSize)
	if err != nil {
		return nil, rpc.Internalf("list generations: %w", err)
	}

	res := userv1.ListConfigGenerationsResponse{
		Generations: make([]*userv1.ConfigGeneration, len(generations)),
	}

	for i, gen := range generations {
		res.Generations[i] = configGenerationToRPC(gen)
	}

	return connect.NewResponse(&res), nil
}

// GetSchema implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) GetSchema(
	ctx context.Context, req *connect.Request[userv1.GetSchemaRequest],
) (*connect.Response[userv1.GetSchemaResponse], error) {
	_, err := rpc.RequireAnyScope(ctx,
		ScopeSchemaAdmin, ScopeSchemaRead)
	if err != nil {
		return nil, err
	}

	if req.Msg.Name == "" {
		return nil, rpc.RequiredArgument("name")
	}

	schema, err := s.store.GetSchema(ctx, req.Msg.Name, req.Msg.Version)
	if errors.Is(err, ErrSchemaNotFound) {
		return nil, rpc.NotFound("no such schema")
	} else if err != nil {
		return nil, rpc.Internalf("get schema: %w", err)
	}

	return connect.NewResponse(&userv1.GetSchemaResponse{
		Version: schema.Version,
		Spec:    string(schema.Spec),
		Usage:   schemaUsageToRPC(schema.Usage),
	}), nil
}

// GetDeprecations implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) GetDeprecations(
	ctx context.Context, _ *connect.Request[userv1.GetDeprecationsRequest],
) (*connect.Response[userv1.GetDeprecationsResponse], error) {
	_, err := rpc.RequireAnyScope(ctx,
		ScopeSchemaAdmin, ScopeSchemaRead)
	if err != nil {
		return nil, err
	}

	deprecations, err := s.store.GetDeprecations(ctx)
	if err != nil {
		return nil, rpc.Internalf("list deprecations: %w", err)
	}

	res := userv1.GetDeprecationsResponse{
		Deprecations: make([]*userv1.Deprecation, len(deprecations)),
	}

	for i, dep := range deprecations {
		res.Deprecations[i] = &userv1.Deprecation{
			Label:    dep.Label,
			Enforced: dep.Enforced,
		}
	}

	return connect.NewResponse(&res), nil
}

// UpdateDeprecation implements [userv1connect.ConfigurationServiceHandler].
func (s *ConfigurationService) UpdateDeprecation(
	ctx context.Context, req *connect.Request[userv1.UpdateDeprecationRequest],
) (*connect.Response[userv1.UpdateDeprecationResponse], error) {
	_, err := rpc.RequireAnyScope(ctx, ScopeSchemaAdmin)
	if err != nil {
		return nil, err
	}

	if req.Msg.Deprecation == nil {
		return nil, rpc.RequiredArgument("deprecation")
	}

	if req.Msg.Deprecation.Label == "" {
		return nil, rpc.RequiredArgument("deprecation.label")
	}

	err = s.store.UpdateDeprecation(ctx, Deprecation{
		Label:    req.Msg.Deprecation.Label,
		Enforced: req.Msg.Deprecation.Enforced,
	})
	if err != nil {
		return nil, rpc.Internalf("update deprecation: %w", err)
	}

	return connect.NewResponse(&userv1.UpdateDeprecationResponse{}), nil
}

func configGenerationToRPC(gen *ConfigGeneration) *userv1.ConfigGeneration {
	res := userv1.ConfigGeneration{
		Id:          gen.ID,
		Description: gen.Description,
		Active:      gen.Active,
		Created:     gen.Created.Format(time.RFC3339),
		Schemas: make(
			[]*userv1.ConfigGenerationSchema, len(gen.Schemas)),
	}

	if gen.Activated != nil {
		res.Activated = gen.Activated.Format(time.RFC3339)
	}

	for i, schema := range gen.Schemas {
		res.Schemas[i] = &userv1.ConfigGenerationSchema{
			Name:    schema.Name,
			Version: schema.Version,
			Spec:    string(schema.Spec),
			Usage:   schemaUsageToRPC(schema.Usage),
		}
	}

	return &res
}

func schemaUsageFromRPC(usage userv1.SchemaUsage) (postgres.SchemaUsage, error) {
	switch usage {
	case userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS:
		return postgres.SchemaUsageSettings, nil
	case userv1.SchemaUsage_SCHEMA_USAGE_INBOX:
		return postgres.SchemaUsageInbox, nil
	case userv1.SchemaUsage_SCHEMA_USAGE_COMMENTS:
		return postgres.SchemaUsageComments, nil
	case userv1.SchemaUsage_SCHEMA_USAGE_UNSPECIFIED,
		userv1.SchemaUsage_SCHEMA_USAGE_EDITORIAL,
		userv1.SchemaUsage_SCHEMA_USAGE_DISTRIBUTION:
		return "", fmt.Errorf(
			"usage must be one of %q, %q or %q",
			userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS,
			userv1.SchemaUsage_SCHEMA_USAGE_INBOX,
			userv1.SchemaUsage_SCHEMA_USAGE_COMMENTS)
	default:
		return "", fmt.Errorf("unknown usage %d", usage)
	}
}

func schemaUsageToRPC(usage postgres.SchemaUsage) userv1.SchemaUsage {
	switch usage {
	case postgres.SchemaUsageSettings:
		return userv1.SchemaUsage_SCHEMA_USAGE_SETTINGS
	case postgres.SchemaUsageInbox:
		return userv1.SchemaUsage_SCHEMA_USAGE_INBOX
	case postgres.SchemaUsageComments:
		return userv1.SchemaUsage_SCHEMA_USAGE_COMMENTS
	default:
		return userv1.SchemaUsage_SCHEMA_USAGE_UNSPECIFIED
	}
}
