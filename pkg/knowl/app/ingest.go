package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"strings"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/internal/maintenanceauthority"
	"github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

var (
	ErrOperationNotApplyable = errors.New("operation is not ready to apply")
	ErrMaintainerUnavailable = errors.New("knowl maintainer is unavailable")
	ErrProjection            = errors.New("canonical content committed but projection failed")
)

const (
	defaultReadPages      = 20
	defaultReadBytes      = 4 << 20
	defaultReadCharacters = 256 << 10
	defaultReadDepth      = 8
	rootCatalogPath       = "wiki/index.md"
	defaultLeaseDuration  = 5 * time.Minute
)

// IngestOptions configures bounded planning and the review gate.
type IngestOptions struct {
	ApplyCoordinator ApplyCoordinator
	// CatalogLimits bounds complete navigation independently of ReadLimits.Pages.
	// An entirely zero value selects defaults; custom values must set every field.
	CatalogLimits knowl.CatalogLimits
	Output        knowl.OutputSettings
	// InputLimits bounds the complete source request; zero selects 4 MiB.
	InputLimits   knowl.MaintenanceInputLimits
	PlanLimits    PlanLimits
	ReadLimits    knowl.ReadLimits
	LeaseDuration time.Duration
	AutoApply     bool
}

// DefaultReadLimits returns the local bounded context defaults.
func DefaultReadLimits() knowl.ReadLimits {
	return knowl.ReadLimits{
		Pages:      defaultReadPages,
		Bytes:      defaultReadBytes,
		Characters: defaultReadCharacters,
		Depth:      defaultReadDepth,
		Deadline:   30 * time.Second,
	}
}

// IngestResult contains the durable operation and any plan or commit produced by this call.
type IngestResult struct {
	Operation knowl.Operation
	Plan      knowl.ValidatedEditPlan
	Staged    knowl.StagedChange
	Commit    *knowl.ContentCommit
	// Budget is transient for this planning call; replay does not reconstruct it.
	Budget *knowl.MaintenanceBudgetReport
	// Retrieval is transient when a custom operation store cannot persist reports.
	Retrieval *knowl.RetrievalReport
	// Context is transient when a custom operation store cannot persist snapshots.
	Context    *knowl.OperationContextReport
	Correction *knowl.OperationCorrectionReport
}

// IngestSubmission is the durable handoff from request-time source acceptance
// to host-owned maintenance execution.
type IngestSubmission struct {
	Operation knowl.Operation
	accepted  knowl.AcceptedSource
	schema    knowl.SchemaDocument
	new       bool
}

// NeedsExecution reports whether this submission created work for the host queue.
func (submission IngestSubmission) NeedsExecution() bool { return submission.new }

// AcceptedMaintenanceRequest identifies one configured textual source revision
// that has already been accepted into immutable raw storage.
type AcceptedMaintenanceRequest struct {
	Priority                    knowl.SourcePriority `json:"-"`
	Source                      knowl.AcceptedSource `json:"source"`
	SourceDocument              knowl.SourceDocument `json:"source_document"`
	ContentType                 string               `json:"content_type"`
	PreviousMaintenanceRevision string               `json:"previous_maintenance_revision,omitempty"`
	PreviousOperationID         knowl.OperationID    `json:"previous_operation_id,omitempty"`
	PreviousGeneration          string               `json:"previous_generation,omitempty"`
}

// MaintenanceOutcome is the bounded decision made while reconciling accepted
// source work against its current effective maintenance policy.
type MaintenanceOutcome string

const (
	MaintenanceQueued     MaintenanceOutcome = "queued"
	MaintenanceReplayed   MaintenanceOutcome = "replayed"
	MaintenanceConverged  MaintenanceOutcome = "converged"
	MaintenanceManualGate MaintenanceOutcome = "manual_gate"
)

// MaintenanceReservation is the bounded durable handoff returned to source
// reconciliation. Replayed reports that the operation already existed.
type MaintenanceReservation struct {
	OperationID      knowl.OperationID  `json:"operation_id"`
	Generation       string             `json:"generation,omitempty"`
	PolicyGeneration string             `json:"-"`
	Outcome          MaintenanceOutcome `json:"outcome,omitempty"`
	Replayed         bool               `json:"replayed"`
}

// SourceMaintenanceQueue reserves already accepted source revisions for the
// existing host-owned operation scheduler.
type SourceMaintenanceQueue interface {
	ReserveAccepted(ctx context.Context, request AcceptedMaintenanceRequest) (MaintenanceReservation, error)
}

// ApplyResult contains the durable operation and the canonical commit, when one occurred.
type ApplyResult struct {
	Operation knowl.Operation
	Commit    *knowl.ContentCommit
}

// IngestService coordinates source acceptance, planning, review, commit, and projection.
type IngestService struct {
	applyCoordinator ApplyCoordinator
	outputPolicy     knowl.OutputCorrectionPolicy
	retrievalPolicy  *MaintenanceRetrievalPolicy
	content          ContentStore
	operations       OperationStore
	index            SearchIndex
	maintainer       Maintainer
	requestSizer     MaintenanceRequestSizer
	requestBudget    knowl.MaintenanceRequestBudget
	catalogLimits    knowl.CatalogLimits
	planLimits       PlanLimits
	readLimits       knowl.ReadLimits
	leaseDuration    time.Duration
	autoApply        bool
}

var _ interface {
	Submit(ctx context.Context, envelope knowl.SourceEnvelope) (IngestSubmission, error)
	SourceMaintenanceQueue
	Execute(ctx context.Context, submission IngestSubmission) (IngestResult, error)
	RunToTerminal(ctx context.Context, claim knowl.WorkClaim) (IngestResult, error)
	Ingest(ctx context.Context, envelope knowl.SourceEnvelope) (IngestResult, error)
	Apply(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (ApplyResult, error)
	Recover(ctx context.Context) ([]knowl.RecoveryResult, error)
} = (*IngestService)(nil)

// NewIngestService constructs the application workflow with conservative defaults.
func NewIngestService(content ContentStore, operations OperationStore, index SearchIndex, maintainer Maintainer, options IngestOptions) (*IngestService, error) {
	if content == nil || operations == nil || index == nil {
		return nil, fmt.Errorf("ingest dependencies are required")
	}
	catalogLimits, err := NormalizeCatalogLimits(options.CatalogLimits)
	if err != nil {
		return nil, err
	}
	requestBudget, requestSizer, err := sourceRequestBudget(maintainer, options.InputLimits)
	if err != nil {
		return nil, err
	}
	options.CatalogLimits = catalogLimits
	_, supported := maintainer.(ValidatingMaintainer)
	outputPolicy, err := EffectiveOutputCorrectionPolicy(options.Output, supported)
	if err != nil {
		return nil, err
	}
	if options.PlanLimits == (PlanLimits{}) {
		options.PlanLimits = DefaultPlanLimits()
	}
	if options.PlanLimits.MaxFiles <= 0 || options.PlanLimits.MaxFileBytes <= 0 || options.PlanLimits.MaxSourceRefs <= 0 || options.PlanLimits.MaxRationaleSize <= 0 {
		return nil, fmt.Errorf("invalid ingest plan limits: %w", ErrPlanInvalid)
	}
	if options.ReadLimits == (knowl.ReadLimits{}) {
		options.ReadLimits = DefaultReadLimits()
	}
	if options.ReadLimits.Pages <= 0 || options.ReadLimits.Bytes <= 0 || options.ReadLimits.Characters <= 0 || options.ReadLimits.Depth <= 0 {
		return nil, fmt.Errorf("invalid ingest read limits")
	}
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = defaultLeaseDuration
	}
	var retrievalPolicy *MaintenanceRetrievalPolicy
	if provider, ok := index.(MaintenanceRetrievalPolicyProvider); ok {
		retrievalPolicy = provider.MaintenanceRetrievalPolicy()
	}
	if err := validateMaintenanceRetrievalPolicy(retrievalPolicy); err != nil {
		return nil, err
	}
	if retrievalPolicy != nil {
		copied := *retrievalPolicy
		retrievalPolicy = &copied
	}
	return &IngestService{
		applyCoordinator: options.ApplyCoordinator,
		outputPolicy:     outputPolicy,
		retrievalPolicy:  retrievalPolicy,
		content:          content,
		operations:       operations,
		index:            index,
		maintainer:       maintainer,
		requestSizer:     requestSizer,
		requestBudget:    requestBudget,
		catalogLimits:    options.CatalogLimits,
		planLimits:       options.PlanLimits,
		readLimits:       options.ReadLimits,
		leaseDuration:    options.LeaseDuration,
		autoApply:        options.AutoApply,
	}, nil
}

// Submit accepts one immutable source revision and reserves its durable operation.
// It does not invoke the maintainer or make canonical workspace changes.
func (service *IngestService) Submit(ctx context.Context, envelope knowl.SourceEnvelope) (IngestSubmission, error) {
	ctx = nonNilContext(ctx)
	if err := contextErr(ctx); err != nil {
		return IngestSubmission{}, err
	}
	if err := service.requireMaintainer(); err != nil {
		return IngestSubmission{}, err
	}
	accepted, err := service.acceptSource(ctx, envelope)
	if err != nil {
		return IngestSubmission{}, fmt.Errorf("accept source: %w", err)
	}
	return service.submitAccepted(ctx, accepted)
}

// acceptSource owns the coordinator boundary for standalone raw-source
// publication. Callers must invoke it before entering any later apply section.
func (service *IngestService) acceptSource(ctx context.Context, envelope knowl.SourceEnvelope) (knowl.AcceptedSource, error) {
	release, err := acquireApplyScope(ctx, service.applyCoordinator, envelope.Scope)
	if err != nil {
		return knowl.AcceptedSource{}, err
	}
	defer release()
	return service.content.AcceptSource(ctx, envelope)
}

// ReserveAccepted reserves maintenance for one structured textual revision
// without accepting or reading the raw bytes again.
func (service *IngestService) ReserveAccepted(ctx context.Context, request AcceptedMaintenanceRequest) (MaintenanceReservation, error) {
	ctx = nonNilContext(ctx)
	if err := contextErr(ctx); err != nil {
		return MaintenanceReservation{}, err
	}
	if err := service.requireMaintainer(); err != nil {
		return MaintenanceReservation{}, err
	}
	accepted, err := normalizeAcceptedMaintenanceRequest(request)
	if err != nil {
		return MaintenanceReservation{}, err
	}
	readCtx, cancel := service.boundedContext(ctx)
	defer cancel()
	schema, err := service.content.Schema(readCtx, accepted.Scope)
	if err != nil {
		return MaintenanceReservation{}, fmt.Errorf("read schema: %w", err)
	}
	generation, err := service.maintenanceGeneration(schema)
	if err != nil {
		return MaintenanceReservation{}, err
	}
	if request.PreviousMaintenanceRevision == accepted.Version.Version && request.PreviousOperationID != "" {
		decision, decided, decisionErr := service.decidePreviousMaintenance(readCtx, accepted.Scope, request, generation)
		if decisionErr != nil {
			return MaintenanceReservation{}, decisionErr
		}
		if decided {
			return decision, nil
		}
	}
	submission, err := service.submitAcceptedWithSchema(readCtx, accepted, schema, generation, request.Priority)
	if err != nil {
		return MaintenanceReservation{}, err
	}
	if submission.accepted.SourceDocument != accepted.SourceDocument {
		return MaintenanceReservation{}, ErrSourceInvalid
	}
	outcome := MaintenanceQueued
	if !submission.NeedsExecution() {
		outcome = MaintenanceReplayed
	}
	return MaintenanceReservation{OperationID: submission.Operation.ID, Generation: generation, PolicyGeneration: generation, Outcome: outcome, Replayed: !submission.NeedsExecution()}, nil
}

func (service *IngestService) submitAccepted(ctx context.Context, accepted knowl.AcceptedSource) (IngestSubmission, error) {
	readCtx, cancel := service.boundedContext(ctx)
	defer cancel()
	schema, err := service.content.Schema(readCtx, accepted.Scope)
	if err != nil {
		return IngestSubmission{}, fmt.Errorf("read schema: %w", err)
	}
	generation, err := service.maintenanceGeneration(schema)
	if err != nil {
		return IngestSubmission{}, err
	}
	return service.submitAcceptedWithSchema(readCtx, accepted, schema, generation, knowl.SourcePriorityNormal)
}

func (service *IngestService) submitAcceptedWithSchema(ctx context.Context, accepted knowl.AcceptedSource, schema knowl.SchemaDocument, generation string, priority knowl.SourcePriority) (IngestSubmission, error) {
	key := knowl.OperationKey{Scope: accepted.Scope, Source: accepted.Source, Version: accepted.Version, MaintenanceGeneration: generation}
	reservation, err := service.operations.Reserve(ctx, key, knowl.OperationMeta{
		Priority:              priority,
		Key:                   key,
		AcceptedSource:        accepted,
		Schema:                schema,
		SchemaDigest:          schema.Digest,
		MaintenanceGeneration: generation,
		CreatedAt:             time.Now().UTC(),
	})
	if err != nil {
		return IngestSubmission{}, fmt.Errorf("reserve operation: %w", err)
	}
	return IngestSubmission{
		Operation: reservation.Operation,
		accepted:  reservation.Descriptor.Source,
		schema:    reservation.Descriptor.Schema,
		new:       reservation.New,
	}, nil
}

func (service *IngestService) maintenanceGeneration(schema knowl.SchemaDocument) (string, error) {
	policy := SourceMaintenancePolicy(schema.Digest, service.readLimits, service.planLimits)
	policy.Retrieval = service.retrievalPolicy
	policy.CatalogLimits = service.catalogLimits
	policy.InputLimits = knowl.MaintenanceInputLimits{MaxRequestBytes: service.requestBudget.MaxBytes}
	policy.RequestFormatVersion = service.requestBudget.FormatVersion
	policy.RequestReservedBytes = service.requestBudget.ReservedBytes
	policy.Output = &service.outputPolicy
	generation, err := MaintenancePolicyGeneration(policy)
	if err != nil {
		return "", fmt.Errorf("compute maintenance policy generation: %w", err)
	}
	return generation, nil
}

// CurrentMaintenancePolicy returns the current schema snapshot and its
// effective source-maintenance generation for an explicit manual transition.
func (service *IngestService) CurrentMaintenancePolicy(ctx context.Context, scope knowl.ScopeRef) (knowl.SchemaDocument, string, error) {
	ctx = nonNilContext(ctx)
	if err := contextErr(ctx); err != nil {
		return knowl.SchemaDocument{}, "", err
	}
	readCtx, cancel := service.boundedContext(ctx)
	defer cancel()
	schema, err := service.content.Schema(readCtx, scope)
	if err != nil {
		return knowl.SchemaDocument{}, "", fmt.Errorf("read schema: %w", err)
	}
	generation, err := service.maintenanceGeneration(schema)
	return schema, generation, err
}

func (service *IngestService) decidePreviousMaintenance(ctx context.Context, scope knowl.ScopeRef, request AcceptedMaintenanceRequest, generation string) (MaintenanceReservation, bool, error) {
	previous, err := service.operations.Operation(ctx, scope, request.PreviousOperationID)
	if errors.Is(err, ErrOperationNotFound) {
		return MaintenanceReservation{}, false, nil
	}
	if err != nil {
		return MaintenanceReservation{}, false, fmt.Errorf("read previous maintenance operation: %w", err)
	}
	if previous.Key.Scope != request.Source.Scope || previous.Key.Source != request.Source.Source ||
		previous.Key.Version != request.Source.Version || previous.Key.MaintenanceGeneration != request.PreviousGeneration {
		return MaintenanceReservation{OperationID: previous.ID, Generation: request.PreviousGeneration, PolicyGeneration: generation, Outcome: MaintenanceManualGate}, true, nil
	}
	if request.PreviousGeneration == generation {
		switch previous.Status {
		case knowl.StatusCommitted:
			return MaintenanceReservation{OperationID: previous.ID, Generation: generation, PolicyGeneration: generation, Outcome: MaintenanceConverged}, true, nil
		case knowl.StatusFailed:
			return MaintenanceReservation{OperationID: previous.ID, Generation: generation, PolicyGeneration: generation, Outcome: MaintenanceManualGate}, true, nil
		default:
			return MaintenanceReservation{OperationID: previous.ID, Generation: generation, PolicyGeneration: generation, Outcome: MaintenanceReplayed, Replayed: true}, true, nil
		}
	}
	if previous.Status == knowl.StatusCommitted ||
		(previous.Status == knowl.StatusFailed && previous.Failure != nil && previous.Failure.Class == "source") {
		return MaintenanceReservation{}, false, nil
	}
	return MaintenanceReservation{OperationID: previous.ID, Generation: request.PreviousGeneration, PolicyGeneration: generation, Outcome: MaintenanceManualGate}, true, nil
}

func normalizeAcceptedMaintenanceRequest(request AcceptedMaintenanceRequest) (knowl.AcceptedSource, error) {
	accepted := request.Source
	contentType, _, err := mime.ParseMediaType(request.ContentType)
	if err != nil || !strings.HasPrefix(strings.ToLower(contentType), "text/") || request.ContentType != accepted.MediaType ||
		request.SourceDocument == (knowl.SourceDocument{}) ||
		(request.PreviousMaintenanceRevision == "") != (request.PreviousOperationID == "") ||
		!validStoredText(request.PreviousMaintenanceRevision, maxRevisionBytes, true) ||
		!validStoredText(string(request.PreviousOperationID), 4096, true) ||
		!validOptionalGeneration(request.PreviousGeneration) ||
		(request.PreviousOperationID == "" && request.PreviousGeneration != "") {
		return knowl.AcceptedSource{}, ErrSourceInvalid
	}
	document, err := ResolveSourceDocument(request.SourceDocument.SourceID, accepted, request.SourceDocument)
	if err != nil {
		return knowl.AcceptedSource{}, err
	}
	if request.SourceDocument != document {
		return knowl.AcceptedSource{}, ErrSourceInvalid
	}
	accepted.SourceDocument = document
	return accepted, nil
}

// Execute runs host-owned maintenance for a previously accepted source revision.
func (service *IngestService) Execute(ctx context.Context, submission IngestSubmission) (IngestResult, error) {
	return service.execute(ctx, submission, nil, false)
}

// RunToTerminal reconciles one exclusively claimed durable operation through
// the public sidecar path. Review is an internal convenience, not a runner stop.
func (service *IngestService) RunToTerminal(ctx context.Context, claim knowl.WorkClaim) (IngestResult, error) {
	ctx = nonNilContext(ctx)
	if err := contextErr(ctx); err != nil {
		return IngestResult{}, err
	}
	if err := service.requireMaintainer(); err != nil {
		return IngestResult{}, err
	}
	id := claim.Operation.ID
	descriptor := claim.Descriptor
	if id == "" || descriptor.OperationID != id || strings.TrimSpace(claim.Lease.Token) == "" {
		return IngestResult{}, ErrExecutionDescriptorUnavailable
	}
	operation, err := service.operations.Operation(ctx, descriptor.Source.Scope, id)
	if err != nil {
		return IngestResult{}, fmt.Errorf("read claimed operation: %w", err)
	}
	if operation.ID != id || operation.Key.Scope != descriptor.Source.Scope {
		return IngestResult{}, ErrExecutionDescriptorUnavailable
	}
	if err := ValidateExecutionDescriptor(operation.Key, descriptor); err != nil {
		return IngestResult{}, err
	}
	result := IngestResult{Operation: operation, Retrieval: operation.Retrieval, Context: operation.Context}
	if terminalOperation(operation.Status) {
		return result, nil
	}
	submission := IngestSubmission{Operation: operation, accepted: descriptor.Source, schema: descriptor.Schema}
	staged, loadErr := service.content.LoadStage(ctx, operation.Key.Scope, id)
	if err := service.requireCurrentGenerationOrCommittedReplay(ctx, operation, submission.schema, staged, loadErr); err != nil {
		return service.failIngest(ctx, result, failureClass(err), err)
	}
	switch {
	case loadErr == nil:
		result.Staged = staged
		if operation.Status == knowl.StatusReceived {
			if err := service.saveStagedPlan(ctx, operation, staged); err != nil {
				return service.failIngest(ctx, result, "operation", err)
			}
		}
	case errors.Is(loadErr, ErrStageNotFound) && operation.Status == knowl.StatusReceived:
		superseded, current, supersedeErr := service.supersedeChangedSchema(ctx, result, submission)
		if supersedeErr != nil {
			return result, supersedeErr
		}
		if superseded {
			return current, nil
		}
		planned, planErr := service.prepareStage(ctx, submission, nil)
		result.withPreparation(planned, operation.WorkAttempt)
		if planErr != nil {
			return service.failIngest(ctx, result, failureClass(planErr), planErr)
		}
		result.Plan = planned.Plan
		result.Staged = planned.Staged
		result.Budget = planned.Budget
		if err := service.saveStagedPlan(ctx, operation, planned.Staged); err != nil {
			return service.failIngest(ctx, result, "operation", err)
		}
	default:
		return service.failIngest(ctx, result, "staging", loadErr)
	}
	applied, err := service.apply(ctx, operation.Key.Scope, id, result.Staged)
	result.Operation = applied.Operation
	result.Commit = applied.Commit
	return result, err
}

func (service *IngestService) supersedeChangedSchema(
	ctx context.Context,
	result IngestResult,
	submission IngestSubmission,
) (bool, IngestResult, error) {
	schema, generation, err := service.CurrentMaintenancePolicy(ctx, submission.accepted.Scope)
	if err != nil {
		return false, result, err
	}
	if schema.Digest == submission.schema.Digest {
		return false, result, nil
	}
	successor, err := service.submitAcceptedWithSchema(ctx, submission.accepted, schema, generation, knowl.SourcePriorityNormal)
	if err != nil {
		return false, result, fmt.Errorf("reserve current-schema operation: %w", err)
	}
	if successor.Operation.ID == result.Operation.ID {
		return false, result, ErrExecutionDescriptorUnavailable
	}
	failure := knowl.Failure{
		Class:       "maintenance_policy",
		Reason:      "superseded",
		OperationID: string(result.Operation.ID),
	}
	stateCtx := durableContext(ctx)
	if err := service.operations.Fail(stateCtx, result.Operation.ID, failure); err != nil {
		return false, result, fmt.Errorf("supersede stale-schema operation: %w", err)
	}
	operation, err := service.operations.Operation(stateCtx, result.Operation.Key.Scope, result.Operation.ID)
	if err != nil {
		return false, result, fmt.Errorf("read superseded operation: %w", err)
	}
	result.Operation = operation
	return true, result, nil
}

// FailSubmission records a failure after durable submission could not be scheduled.
func (service *IngestService) FailSubmission(ctx context.Context, submission IngestSubmission, class string) error {
	if err := service.operations.Fail(durableContext(ctx), submission.Operation.ID, knowl.Failure{
		Class:       class,
		OperationID: string(submission.Operation.ID),
	}); err != nil {
		return fmt.Errorf("record %s failure: %w", class, err)
	}
	return nil
}

// Ingest is a synchronous application convenience that submits then executes one source revision.
func (service *IngestService) Ingest(ctx context.Context, envelope knowl.SourceEnvelope) (IngestResult, error) {
	return service.ingest(ctx, envelope, nil, false)
}

// Preview accepts and stages one source revision without applying it, even when auto-apply is enabled.
func (service *IngestService) Preview(ctx context.Context, envelope knowl.SourceEnvelope) (IngestResult, error) {
	return service.ingest(ctx, envelope, nil, true)
}

// FilePlan files an explicitly supplied query or maintenance plan through the same ingest gate.
func (service *IngestService) FilePlan(ctx context.Context, envelope knowl.SourceEnvelope, plan knowl.ModelEditPlan) (IngestResult, error) {
	return service.ingest(ctx, envelope, &plan, false)
}

func (service *IngestService) ingest(ctx context.Context, envelope knowl.SourceEnvelope, suppliedPlan *knowl.ModelEditPlan, forceReview bool) (IngestResult, error) {
	submission, err := service.Submit(ctx, envelope)
	if err != nil {
		return IngestResult{}, err
	}
	return service.execute(ctx, submission, suppliedPlan, forceReview)
}

func (service *IngestService) execute(ctx context.Context, submission IngestSubmission, suppliedPlan *knowl.ModelEditPlan, forceReview bool) (executionResult IngestResult, executionErr error) {
	ctx = nonNilContext(ctx)
	if err := contextErr(ctx); err != nil {
		return IngestResult{}, err
	}
	if err := service.requireMaintainer(); err != nil {
		return IngestResult{}, err
	}
	operation, err := service.operations.Operation(ctx, submission.Operation.Key.Scope, submission.Operation.ID)
	if err != nil {
		return IngestResult{Operation: submission.Operation}, fmt.Errorf("read submitted operation: %w", err)
	}
	result := IngestResult{Operation: operation, Retrieval: operation.Retrieval, Context: operation.Context}
	switch operation.Status {
	case knowl.StatusCommitted, knowl.StatusAwaitingReview, knowl.StatusApplying, knowl.StatusFailed:
		return result, nil
	}

	descriptor, err := service.operations.Execution(ctx, operation.Key.Scope, operation.ID)
	if err != nil {
		return result, fmt.Errorf("read submitted execution: %w", err)
	}
	if err := ValidateExecutionDescriptor(operation.Key, descriptor); err != nil {
		return result, err
	}
	submission.Operation = operation
	submission.accepted = descriptor.Source
	submission.schema = descriptor.Schema
	var prepared preparedStage
	staged, loadErr := service.content.LoadStage(ctx, operation.Key.Scope, operation.ID)
	if err := service.requireCurrentGenerationOrCommittedReplay(ctx, operation, submission.schema, staged, loadErr); err != nil {
		return service.failIngest(ctx, result, failureClass(err), err)
	}
	switch {
	case loadErr == nil:
		prepared.Staged = staged
	case errors.Is(loadErr, ErrStageNotFound) && operation.Status == knowl.StatusReceived:
		lease, claimErr := newLease(time.Now().UTC(), service.leaseDuration)
		if claimErr != nil {
			return result, claimErr
		}
		claim, claimErr := service.operations.ClaimOperation(ctx, operation.Key.Scope, operation.ID, knowl.WorkLease(lease))
		if errors.Is(claimErr, ErrNoReadyOperation) {
			current, readErr := service.operations.Operation(ctx, operation.Key.Scope, operation.ID)
			return IngestResult{Operation: current, Retrieval: current.Retrieval, Context: current.Context}, readErr
		}
		if claimErr != nil {
			return result, claimErr
		}
		operation = claim.Operation
		submission.Operation = operation
		result.Operation = operation
		executionCtx, cancelExecution := context.WithCancel(ctx)
		renewalCtx, stopRenewal := context.WithCancel(ctx)
		renewalDone := make(chan string, 1)
		go func() {
			renewalDone <- renewExecutionClaim(renewalCtx, cancelExecution, service.operations, claim, service.leaseDuration)
		}()
		defer func() {
			stopRenewal()
			token := <-renewalDone
			cancelExecution()
			stateCtx, cancel := context.WithTimeout(durableContext(ctx), 5*time.Second)
			defer cancel()
			releaseErr := service.operations.ReleaseClaim(stateCtx, operation.Key.Scope, operation.ID, token)
			if releaseErr != nil && !terminalOperation(executionResult.Operation.Status) {
				executionErr = errors.Join(executionErr, releaseErr)
			}
		}()
		ctx = executionCtx
		var err error
		prepared, err = service.prepareStage(ctx, submission, suppliedPlan)
		result.withPreparation(prepared, operation.WorkAttempt)
		if err != nil {
			return service.failIngest(ctx, result, failureClass(err), err)
		}
	default:
		return service.failIngest(ctx, result, "staging", loadErr)
	}
	result.Plan = prepared.Plan
	result.Staged = prepared.Staged
	result.Budget = prepared.Budget
	if err := service.saveStagedPlan(ctx, operation, prepared.Staged); err != nil {
		if advanced, current, readErr := service.advancedIngest(ctx, submission.accepted.Scope, operation.ID); readErr == nil {
			if advanced {
				return current, nil
			}
			return current, fmt.Errorf("concurrent plan did not win: %w", err)
		}
		return service.failIngest(ctx, result, "operation", err)
	}
	if forceReview || !service.autoApply {
		if err := service.operations.MarkAwaitingReview(ctx, operation.ID); err != nil {
			if advanced, current, readErr := service.advancedIngest(ctx, submission.accepted.Scope, operation.ID); readErr == nil {
				if advanced {
					return current, nil
				}
				return current, fmt.Errorf("concurrent review transition did not win: %w", err)
			}
			return service.failIngest(ctx, result, "operation", err)
		}
		result.Operation, err = service.operations.Operation(ctx, submission.accepted.Scope, operation.ID)
		if err != nil {
			return result, fmt.Errorf("read planned operation: %w", err)
		}
		return result, nil
	}

	applied, err := service.apply(ctx, submission.accepted.Scope, operation.ID, prepared.Staged)
	result.Operation = applied.Operation
	result.Commit = applied.Commit
	return result, err
}

type preparedStage struct {
	Correction          *knowl.OperationCorrectionReport
	CorrectionPersisted bool
	Plan                knowl.ValidatedEditPlan
	Staged              knowl.StagedChange
	Budget              *knowl.MaintenanceBudgetReport
	Retrieval           *knowl.RetrievalReport
	RetrievalPersisted  bool
	Context             *knowl.OperationContextReport
	ContextPersisted    bool
}

func (result *IngestResult) withPreparation(prepared preparedStage, attempt int) {
	result.Correction = prepared.Correction
	result.Staged = prepared.Staged
	// A fresh preparation replaces prior-attempt failure evidence, including
	// when this attempt produces no diagnostics.
	result.Operation.Diagnostics = append([]knowl.MaintenanceDiagnostic(nil), prepared.Staged.Diagnostics...)
	if prepared.CorrectionPersisted {
		result.Operation.Correction = prepared.Correction
	}
	result.Budget = prepared.Budget
	if prepared.Retrieval != nil {
		result.Retrieval = prepared.Retrieval
	}
	if prepared.RetrievalPersisted && prepared.Retrieval != nil {
		result.Operation.Retrieval = prepared.Retrieval
		result.Operation.RetrievalAttempt = attempt
	}
	if prepared.Context != nil {
		result.Context = prepared.Context
	}
	if prepared.ContextPersisted {
		result.Operation.Context = prepared.Context
	}
}

func (service *IngestService) prepareStage(ctx context.Context, submission IngestSubmission, suppliedPlan *knowl.ModelEditPlan) (prepared preparedStage, preparationErr error) {
	if err := service.requireMaintainer(); err != nil {
		return prepared, err
	}
	expectedGeneration, err := service.maintenanceGeneration(submission.schema)
	if err != nil {
		return prepared, err
	}
	if submission.Operation.Key.MaintenanceGeneration != expectedGeneration {
		return prepared, ErrMaintenancePolicyMismatch
	}
	readCtx, cancel := service.boundedContext(ctx)
	defer cancel()
	sourceText, err := service.content.ReadSource(readCtx, submission.accepted, service.readLimits)
	if err != nil {
		cancel()
		return prepared, fmt.Errorf("source: %w", err)
	}
	summary, err := wiki.SourceSignals(readCtx, sourceText)
	if err != nil {
		cancel()
		return prepared, fmt.Errorf("source_signals: %w", err)
	}
	summary.Source, summary.Version = submission.accepted.Source, submission.accepted.Version
	var pageIDs []knowl.PageID
	var metadata knowl.ContextSelectionDiagnostics
	var report knowl.RetrievalReport
	var reported bool
	if index, ok := service.index.(DiagnosticContextIndex); ok {
		pageIDs, report, metadata, err = index.SelectContextWithDiagnostics(readCtx, submission.accepted.Scope, summary, service.readLimits)
		reported = true
	} else if index, ok := service.index.(ReportedSearchIndex); ok {
		pageIDs, report, err = index.SelectContextWithReport(readCtx, submission.accepted.Scope, summary, service.readLimits)
		reported = true
	} else {
		pageIDs, err = service.index.SelectContext(readCtx, submission.accepted.Scope, summary, service.readLimits)
	}
	if err == nil || len(pageIDs) > 0 {
		snapshot, snapshotErr := pendingContext(pageIDs, metadata, submission.Operation.WorkAttempt, service.readLimits.Pages)
		if snapshotErr != nil {
			return prepared, errors.Join(err, snapshotErr)
		}
		if err != nil {
			snapshot.Outcome = knowl.ContextSelectionFailed
		}
		prepared.Context = &snapshot
	} else if metadata.VectorProjection != nil {
		projection := *metadata.VectorProjection
		prepared.Context = &knowl.OperationContextReport{Version: 1, WorkAttempt: submission.Operation.WorkAttempt, Outcome: knowl.ContextSelectionFailed, VectorProjection: &projection}
	}
	finalized := false
	defer func() {
		if !finalized && prepared.Context != nil {
			preparationErr = errors.Join(preparationErr, service.saveContextReport(ctx, submission, &prepared))
		}
	}()
	if reported {
		if reportErr := ValidateRetrievalReport(report); reportErr != nil {
			return prepared, errors.Join(err, reportErr)
		}
		prepared.Retrieval = &report
		if store, ok := service.operations.(RetrievalReportStore); ok {
			stateCtx, stateCancel := context.WithTimeout(durableContext(ctx), 5*time.Second)
			saveErr := store.SaveRetrievalReport(stateCtx, submission.accepted.Scope, submission.Operation.ID, submission.Operation.WorkAttempt, report)
			stateCancel()
			if saveErr != nil {
				return prepared, errors.Join(err, fmt.Errorf("retrieval_report: %w", saveErr))
			}
			prepared.RetrievalPersisted = true
		}
	}
	if err != nil {
		cancel()
		return prepared, fmt.Errorf("context: %w", err)
	}
	inspection, err := service.content.Inspect(readCtx, submission.accepted.Scope)
	if err != nil {
		cancel()
		return prepared, fmt.Errorf("catalogs: %w", err)
	}
	catalogCount := len(inspection.Catalogs)
	prepared.Context.CatalogCount = &catalogCount
	catalogs, err := catalogGraph(inspection.Catalogs, service.catalogLimits)
	if err != nil {
		cancel()
		return prepared, fmt.Errorf("catalogs: %w", err)
	}
	input := knowl.MaintenanceInput{
		ContractVersion: SourceMaintenanceContractVersion, CatalogLimits: service.catalogLimits,
		InputLimits: knowl.MaintenanceInputLimits{MaxRequestBytes: service.requestBudget.MaxBytes},
		Scope:       submission.accepted.Scope, Schema: submission.schema, Source: submission.accepted,
		SourceText: string(sourceText), Catalogs: catalogs, Limits: service.readLimits,
	}
	input, evidence, err := service.fitSourcePages(readCtx, input, pageIDs, prepared.Context.Pages)
	prepared.Context.Pages, prepared.Context.Budget = evidence.Pages, &evidence.Budget
	if evidence.Budget.UsedBytes != nil {
		prepared.Budget = &knowl.MaintenanceBudgetReport{MaxBytes: evidence.Budget.MaxBytes, UsedBytes: *evidence.Budget.UsedBytes, IncludedCount: evidence.Budget.IncludedCount, OmittedCount: evidence.Budget.OmittedCount}
	}
	cancel()
	if err != nil {
		return prepared, fmt.Errorf("input_assembly: %w", err)
	}
	prepared.Context.Outcome = knowl.ContextAssembled
	if err := contextErr(ctx); err != nil {
		return prepared, err
	}
	finalized = true
	if err := service.saveContextReport(ctx, submission, &prepared); err != nil {
		return prepared, err
	}
	var validated knowl.ValidatedEditPlan
	if suppliedPlan != nil {
		validated, err = ValidateMaintenancePlan(ctx, input, *suppliedPlan, inspection, service.catalogLimits, service.planLimits)
	} else {
		var report knowl.OperationCorrectionReport
		validated, report, err = service.generateSourcePlan(ctx, input, inspection)
		report.WorkAttempt = submission.Operation.WorkAttempt
		prepared.Correction = &report
		saveErr := saveCorrectionReport(ctx, service.operations, submission.accepted.Scope, submission.Operation.ID, service.outputPolicy, report)
		prepared.CorrectionPersisted = saveErr == nil && supportsCorrectionReports(service.operations)
		if err != nil {
			return prepared, err
		}
		if saveErr != nil {
			return prepared, fmt.Errorf("correction_report: %w", saveErr)
		}
	}
	if err != nil {
		return prepared, fmt.Errorf("plan_validation: %w", err)
	}
	validated.OperationID = string(submission.Operation.ID)
	staged, err := service.content.StagePlan(ctx, validated)
	prepared.Staged = staged
	if err != nil {
		return prepared, fmt.Errorf("staging: %w", err)
	}
	prepared.Plan = validated
	return prepared, nil
}

func (service *IngestService) saveContextReport(ctx context.Context, submission IngestSubmission, prepared *preparedStage) error {
	bounded, err := BoundOperationContextReport(*prepared.Context)
	if err != nil {
		return err
	}
	prepared.Context = &bounded
	store, ok := service.operations.(OperationContextReportStore)
	if !ok {
		return nil
	}
	stateCtx, cancel := context.WithTimeout(durableContext(ctx), 5*time.Second)
	defer cancel()
	if err := store.SaveOperationContextReport(stateCtx, submission.accepted.Scope, submission.Operation.ID, submission.Operation.WorkAttempt, bounded); err != nil {
		return fmt.Errorf("context_report: %w", err)
	}
	prepared.ContextPersisted = true
	return nil
}

func (service *IngestService) saveStagedPlan(ctx context.Context, operation knowl.Operation, staged knowl.StagedChange) error {
	// Failure evidence is separate from commit-bound plan warnings. Clear the
	// previous attempt before SavePlan records the current staged warnings.
	if len(operation.Diagnostics) > 0 {
		if err := saveFailureDiagnostics(durableContext(ctx), service.operations, operation.Key.Scope, operation, nil, nil, nil); err != nil {
			return err
		}
	}
	return service.operations.SavePlan(ctx, operation.ID, knowl.PlanSummary{
		OperationID: string(operation.ID), Digest: staged.Digest,
		FileCount: len(staged.Files), CreatedAt: time.Now().UTC(), Diagnostics: staged.Diagnostics,
	})
}

// Apply explicitly applies a planned operation after review.
func (service *IngestService) Apply(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (ApplyResult, error) {
	ctx = nonNilContext(ctx)
	if err := contextErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	if err := service.requireMaintainer(); err != nil {
		return ApplyResult{}, err
	}
	operation, err := service.operations.Operation(ctx, scope, id)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("read operation: %w", err)
	}
	if operation.Status == knowl.StatusCommitted {
		return ApplyResult{Operation: operation}, nil
	}
	if operation.Status == knowl.StatusFailed {
		return ApplyResult{Operation: operation}, fmt.Errorf("operation %q failed: %w", id, ErrOperationNotApplyable)
	}
	descriptor, err := service.operations.Execution(ctx, scope, id)
	if err != nil {
		return ApplyResult{Operation: operation}, fmt.Errorf("read operation execution: %w", err)
	}
	if err := ValidateExecutionDescriptor(operation.Key, descriptor); err != nil {
		return ApplyResult{Operation: operation}, err
	}
	if generationErr := service.requireCurrentMaintenanceGeneration(operation, descriptor.Schema); generationErr != nil {
		staged, loadErr := service.content.LoadStage(ctx, scope, id)
		if err := service.requireCurrentGenerationOrCommittedReplay(ctx, operation, descriptor.Schema, staged, loadErr); err != nil {
			return service.failApply(durableContext(ctx), scope, id, operation, failureClass(err), err, nil)
		}
	}
	return service.apply(ctx, scope, id, knowl.StagedChange{OperationID: string(id)})
}

// Recover rolls back prepared canonical commits before the caller announces readiness.
func (service *IngestService) Recover(ctx context.Context) ([]knowl.RecoveryResult, error) {
	ctx = nonNilContext(ctx)
	results, err := service.content.Recover(ctx)
	if err != nil {
		return nil, err
	}
	return results, nil
}

func (service *IngestService) apply(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, staged knowl.StagedChange) (ApplyResult, error) {
	if err := service.requireMaintainer(); err != nil {
		return ApplyResult{}, err
	}
	tail, err := runApplyTail(ctx, applyTailRequest{
		coordinator: service.applyCoordinator, operations: service.operations, scope: scope, id: id,
		leaseDuration: service.leaseDuration,
		commit:        func(ctx context.Context) (knowl.ContentCommit, error) { return service.content.Commit(ctx, staged) },
		session:       boundMaintenanceSession(service.content, staged, false),
		snapshot:      service.content.Snapshot,
		project:       service.projectCommit,
	})
	result := ApplyResult{Operation: tail.operation, Commit: tail.commit}
	if err == nil {
		return result, nil
	}
	switch tail.stage {
	case applyTailCommit:
		return service.failApply(durableContext(ctx), scope, id, tail.operation, "commit", err, staged.Diagnostics)
	case applyTailProjection:
		return service.failAfterCommit(durableContext(ctx), scope, id, tail.operation, *tail.commit, err)
	case applyTailOutcome:
		return result, fmt.Errorf("record commit outcome: %w", err)
	default:
		return result, err
	}
}

func (service *IngestService) projectCommit(ctx context.Context, operation knowl.Operation, commit knowl.ContentCommit) error {
	generation, err := service.maintenanceGeneration(knowl.SchemaDocument{Digest: commit.Snapshot.SchemaDigest})
	if err != nil {
		return err
	}
	if generation != operation.Key.MaintenanceGeneration {
		if index, ok := service.index.(InferenceFreeProjection); ok {
			return index.ProjectWithoutInference(ctx, commit)
		}
	}
	return service.index.Project(ctx, commit)
}

func (service *IngestService) failAfterCommit(
	ctx context.Context,
	scope knowl.ScopeRef,
	id knowl.OperationID,
	operation knowl.Operation,
	commit knowl.ContentCommit,
	cause error,
) (ApplyResult, error) {
	err := fmt.Errorf("%w: %w", ErrProjection, cause)
	if current, readErr := service.operations.Operation(ctx, scope, id); readErr == nil {
		operation = current
	}
	return ApplyResult{Operation: operation, Commit: &commit}, err
}

func (service *IngestService) failIngest(ctx context.Context, result IngestResult, class string, cause error) (IngestResult, error) {
	if retryableExecutionError(cause) {
		return result, cause
	}
	stateCtx := durableContext(ctx)
	if err := saveFailureDiagnostics(stateCtx, service.operations, result.Operation.Key.Scope, result.Operation, nil, result.Staged.Diagnostics, cause); err != nil {
		return result, errors.Join(cause, err)
	}
	failure := executionFailure(class, result.Operation.ID, cause)
	if err := service.operations.Fail(stateCtx, result.Operation.ID, failure); err != nil {
		return result, errors.Join(cause, fmt.Errorf("record %s failure: %w", class, err))
	}
	operation, err := service.operations.Operation(stateCtx, result.Operation.Key.Scope, result.Operation.ID)
	if err != nil {
		return result, errors.Join(cause, fmt.Errorf("read failed operation: %w", err))
	}
	result.Operation = operation
	return result, fmt.Errorf("%s: %w", class, cause)
}

func (service *IngestService) failApply(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, operation knowl.Operation, class string, cause error, planDiagnostics []knowl.MaintenanceDiagnostic) (ApplyResult, error) {
	if retryableExecutionError(cause) {
		return ApplyResult{Operation: operation}, cause
	}
	stateCtx := durableContext(ctx)
	if err := saveApplyFailureDiagnostics(stateCtx, service.operations, operation.Key.Scope, operation, cause, planDiagnostics); err != nil {
		return ApplyResult{Operation: operation}, errors.Join(cause, err)
	}
	failure := executionFailure(class, id, cause)
	if err := service.operations.Fail(stateCtx, id, failure); err != nil {
		return ApplyResult{Operation: operation}, errors.Join(cause, fmt.Errorf("record %s failure: %w", class, err))
	}
	operation, readErr := service.operations.Operation(stateCtx, scope, id)
	if readErr != nil {
		return ApplyResult{Operation: operation}, errors.Join(cause, fmt.Errorf("read failed operation: %w", readErr))
	}
	return ApplyResult{Operation: operation}, fmt.Errorf("%s: %w", class, cause)
}

func executionFailure(class string, id knowl.OperationID, cause error) knowl.Failure {
	failure := knowl.Failure{Class: class, OperationID: string(id)}
	if classified, ok := ClassifyExecutionFailure(cause); ok {
		failure.Class = classified.Class
		failure.Reason = classified.Reason
	}
	return failure
}

func terminalOperation(status knowl.OperationStatus) bool {
	return status == knowl.StatusCommitted || status == knowl.StatusFailed
}

func retryableExecutionError(err error) bool {
	if failure, ok := ClassifyExecutionFailure(err); ok {
		return failure.Retryable
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrApplyLeaseConflict)
}

func failureClass(err error) string {
	if failure, ok := ClassifyExecutionFailure(err); ok {
		return failure.Class
	}
	message := err.Error()
	if index := strings.IndexByte(message, ':'); index > 0 {
		return message[:index]
	}
	return "operation"
}

func (service *IngestService) advancedIngest(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (bool, IngestResult, error) {
	operation, err := service.operations.Operation(ctx, scope, id)
	if err != nil {
		return false, IngestResult{}, err
	}
	if operation.Status == knowl.StatusReceived || operation.Status == knowl.StatusPlanned {
		return false, IngestResult{}, nil
	}
	return true, IngestResult{Operation: operation, Retrieval: operation.Retrieval, Context: operation.Context}, nil
}

func (service *IngestService) boundedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if service.readLimits.Deadline <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, service.readLimits.Deadline)
}

func (service *IngestService) requireMaintainer() error {
	if service == nil || service.maintainer == nil {
		return ErrMaintainerUnavailable
	}
	return nil
}

func (service *IngestService) requireCurrentMaintenanceGeneration(operation knowl.Operation, schema knowl.SchemaDocument) error {
	generation, err := service.maintenanceGeneration(schema)
	if err != nil {
		return err
	}
	if operation.Key.MaintenanceGeneration != generation {
		return ErrMaintenancePolicyMismatch
	}
	return nil
}

type maintenanceStageInspector interface {
	InspectMaintenanceStage(ctx context.Context, request maintenanceauthority.InspectRequest) (maintenanceauthority.Inspection, error)
}

// requireCurrentGenerationOrCommittedReplay fences obsolete work before it can
// invoke a maintainer or publish a stage. The sole exception is an exact,
// authenticated canonical commit: it must be allowed to finish projection and
// durable outcome recovery without rewriting canonical content.
func (service *IngestService) requireCurrentGenerationOrCommittedReplay(
	ctx context.Context,
	operation knowl.Operation,
	schema knowl.SchemaDocument,
	staged knowl.StagedChange,
	loadErr error,
) error {
	generationErr := service.requireCurrentMaintenanceGeneration(operation, schema)
	if generationErr == nil || !errors.Is(generationErr, ErrMaintenancePolicyMismatch) {
		return generationErr
	}
	inspector, ok := service.content.(maintenanceStageInspector)
	if loadErr != nil || !ok {
		return generationErr
	}
	inspection, err := inspector.InspectMaintenanceStage(ctx, maintenanceauthority.NewInspectRequest(staged, false))
	if err == nil && inspection.Committed != nil {
		return nil
	}
	return generationErr
}

func durableContext(ctx context.Context) context.Context {
	return context.WithoutCancel(nonNilContext(ctx))
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func newLease(now time.Time, duration time.Duration) (knowl.Lease, error) {
	var tokenBytes [16]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return knowl.Lease{}, fmt.Errorf("generate operation lease: %w", err)
	}
	return knowl.Lease{Token: hex.EncodeToString(tokenBytes[:]), ExpiresAt: now.Add(duration)}, nil
}
