// Package app owns Knowl application policy and its consuming ports.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

const (
	maxExecutionSchemaBytes = 4 << 20
	maxPlannerVersionBytes  = 256
	maxOperationScopeBytes  = 1024
)

var (
	// ErrNoReadyOperation reports that durable work inspection found no claimable operation.
	ErrNoReadyOperation = errors.New("no ready Knowl operation")
	// ErrExecutionDescriptorUnavailable reports missing or invalid durable execution inputs.
	ErrExecutionDescriptorUnavailable = errors.New("knowl execution descriptor is unavailable")
	// ErrWorkLeaseConflict reports that another worker owns or replaced a work lease.
	ErrWorkLeaseConflict = errors.New("knowl operation work lease conflicts")
	// ErrStageNotFound reports that no complete staged artifact exists for an operation.
	ErrStageNotFound = errors.New("knowl staged artifact not found")
	// ErrApplyLeaseConflict reports that canonical application is still owned by another attempt.
	ErrApplyLeaseConflict = errors.New("knowl operation application lease conflicts")
)

// ContentStore owns canonical workspace content and recovery.
type ContentStore interface {
	AcceptSource(ctx context.Context, envelope knowl.SourceEnvelope) (knowl.AcceptedSource, error)
	ReadSource(ctx context.Context, source knowl.AcceptedSource, limits knowl.ReadLimits) ([]byte, error)
	Schema(ctx context.Context, scope knowl.ScopeRef) (knowl.SchemaDocument, error)
	ReadPages(ctx context.Context, scope knowl.ScopeRef, ids []knowl.PageID, limits knowl.ReadLimits) ([]knowl.PageSnapshot, error)
	HierarchySnapshotDigest(ctx context.Context, scope knowl.ScopeRef) (string, error)
	StagePlan(ctx context.Context, plan knowl.ValidatedEditPlan) (knowl.StagedChange, error)
	LoadStage(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.StagedChange, error)
	Commit(ctx context.Context, staged knowl.StagedChange) (knowl.ContentCommit, error)
	StageHierarchyPlan(ctx context.Context, id knowl.OperationID, plan knowl.ValidatedHierarchyPlan) (knowl.StagedChange, error)
	LoadHierarchyStage(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.StagedChange, error)
	CommitHierarchy(ctx context.Context, staged knowl.StagedChange) (knowl.ContentCommit, error)
	Recover(ctx context.Context) ([]knowl.RecoveryResult, error)
	Snapshot(ctx context.Context, scope knowl.ScopeRef) (knowl.WorkspaceSnapshot, error)
	Inspect(ctx context.Context, scope knowl.ScopeRef) (knowl.WorkspaceInspection, error)
}

// OperationStore owns durable operation state, leases, and redacted outcomes.
type OperationStore interface {
	Reserve(ctx context.Context, key knowl.OperationKey, meta knowl.OperationMeta) (OperationReservation, error)
	ReserveOperation(ctx context.Context, identity knowl.OperationIdentity, descriptor knowl.ExecutionDescriptor) (OperationReservation, error)
	Execution(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.ExecutionDescriptor, error)
	ResumeReady(ctx context.Context, scope knowl.ScopeRef, limit int) ([]knowl.OperationID, error)
	ClaimReady(ctx context.Context, scope knowl.ScopeRef, lease knowl.WorkLease) (knowl.WorkClaim, error)
	ClaimReadyOrdered(ctx context.Context, scope knowl.ScopeRef, lease knowl.WorkLease, retirementLast bool) (knowl.WorkClaim, error)
	ClaimOperation(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, lease knowl.WorkLease) (knowl.WorkClaim, error)
	RenewClaim(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, currentToken string, next knowl.WorkLease) error
	ReleaseClaim(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, token string) error
	ScheduleRetry(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, token string, failure knowl.Failure, readyAt time.Time) error
	DescriptorFailures(ctx context.Context, scope knowl.ScopeRef, limit int) ([]knowl.OperationID, error)
	SavePlan(ctx context.Context, id knowl.OperationID, summary knowl.PlanSummary) error
	MarkAwaitingReview(ctx context.Context, id knowl.OperationID) error
	MarkApplying(ctx context.Context, id knowl.OperationID, lease knowl.Lease) error
	CommitOutcome(ctx context.Context, id knowl.OperationID, commit knowl.ContentCommit) error
	Fail(ctx context.Context, id knowl.OperationID, failure knowl.Failure) error
	FailClaim(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, token string, failure knowl.Failure) error
	Operation(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.Operation, error)
}

// OperationDiagnosticStore persists bounded page-local failure evidence
// separately from commit-bound plan diagnostics.
type OperationDiagnosticStore interface {
	SaveOperationDiagnostics(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID, workAttempt int, diagnostics []knowl.MaintenanceDiagnostic) error
}

// OperationReservation is the durable result of reserving one immutable source revision.
// New reports whether this call created the operation rather than replaying it.
type OperationReservation struct {
	knowl.Operation
	Descriptor knowl.ExecutionDescriptor
	New        bool
}

// ExecutionDescriptorFromMeta validates reservation inputs and builds the
// bounded descriptor that operational stores persist atomically.
func ExecutionDescriptorFromMeta(id knowl.OperationID, key knowl.OperationKey, meta knowl.OperationMeta) (knowl.ExecutionDescriptor, error) {
	descriptor := knowl.ExecutionDescriptor{
		OperationID: id, Kind: knowl.WorkSourceMaintenance, Source: meta.AcceptedSource, Schema: meta.Schema,
		MaintenanceGeneration: meta.MaintenanceGeneration,
	}
	if err := ValidateExecutionDescriptor(key, descriptor); err != nil {
		return knowl.ExecutionDescriptor{}, err
	}
	if meta.Key != (knowl.OperationKey{}) && meta.Key != key {
		return knowl.ExecutionDescriptor{}, fmt.Errorf("operation metadata key differs: %w", ErrExecutionDescriptorUnavailable)
	}
	if meta.SchemaDigest != "" && meta.SchemaDigest != descriptor.Schema.Digest {
		return knowl.ExecutionDescriptor{}, fmt.Errorf("operation metadata schema digest differs: %w", ErrExecutionDescriptorUnavailable)
	}
	if meta.MaintenanceGeneration != key.MaintenanceGeneration {
		return knowl.ExecutionDescriptor{}, fmt.Errorf("operation metadata maintenance generation differs: %w", ErrExecutionDescriptorUnavailable)
	}
	return descriptor, nil
}

// ValidateExecutionDescriptor verifies durable execution identity and bounded
// schema content without exposing descriptor data in errors.
func ValidateExecutionDescriptor(key knowl.OperationKey, descriptor knowl.ExecutionDescriptor) error {
	if descriptor.Kind != "" && descriptor.Kind != knowl.WorkSourceMaintenance || descriptor.Hierarchy != nil {
		return ErrExecutionDescriptorUnavailable
	}
	wantID, err := SourceOperationID(key)
	if err != nil || descriptor.OperationID != wantID {
		return ErrExecutionDescriptorUnavailable
	}
	source := descriptor.Source
	schema := descriptor.Schema
	if strings.TrimSpace(string(key.Scope)) == "" ||
		strings.TrimSpace(key.Source.Adapter) == "" ||
		strings.TrimSpace(key.Source.ID) == "" ||
		strings.TrimSpace(key.Version.Version) == "" ||
		strings.TrimSpace(key.Version.Digest) == "" ||
		source.Scope != key.Scope || source.Source != key.Source || source.Version != key.Version ||
		strings.TrimSpace(source.MediaType) == "" || !validManifestRef(source.ManifestRef) ||
		schema.Scope != key.Scope || strings.TrimSpace(schema.Digest) == "" ||
		len(schema.Content) == 0 || len(schema.Content) > maxExecutionSchemaBytes ||
		descriptor.MaintenanceGeneration != key.MaintenanceGeneration || !validOptionalGeneration(key.MaintenanceGeneration) {
		return ErrExecutionDescriptorUnavailable
	}
	if source.SourceDocument != (knowl.SourceDocument{}) &&
		(ValidateSourceDocument(source.SourceDocument) != nil || source.SourceDocument.Revision != source.Version.Version) {
		return ErrExecutionDescriptorUnavailable
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(schema.Content))
	if !strings.EqualFold(schema.Digest, digest) {
		return ErrExecutionDescriptorUnavailable
	}
	return nil
}

// SourceOperationID returns the historical source ID for a legacy empty
// generation and a generation-discriminated ID for current maintenance work.
func SourceOperationID(key knowl.OperationKey) (knowl.OperationID, error) {
	if strings.TrimSpace(string(key.Scope)) == "" || strings.TrimSpace(key.Source.Adapter) == "" ||
		strings.TrimSpace(key.Source.ID) == "" || strings.TrimSpace(key.Version.Version) == "" ||
		strings.TrimSpace(key.Version.Digest) == "" || !validOptionalGeneration(key.MaintenanceGeneration) {
		return "", ErrExecutionDescriptorUnavailable
	}
	id := fmt.Sprintf("%s:%s:%s@%s#%s", key.Scope, key.Source.Adapter, key.Source.ID, key.Version.Version,
		key.Version.Digest[:min(len(key.Version.Digest), 16)])
	if key.MaintenanceGeneration != "" {
		id += "~" + key.MaintenanceGeneration[:16]
	}
	return knowl.OperationID(id), nil
}

// OperationIDForIdentity returns the deterministic ID used by non-legacy
// generic work. Legacy source reservations keep their historical ID format.
func OperationIDForIdentity(identity knowl.OperationIdentity) (knowl.OperationID, error) {
	if err := validateOperationIdentity(identity); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", ErrExecutionDescriptorUnavailable
	}
	digest := sha256.Sum256(encoded)
	return knowl.OperationID(fmt.Sprintf("%s:%s#%s", identity.Scope, identity.Kind, hex.EncodeToString(digest[:16]))), nil
}

// RetirementPageOperationIdentity returns the deterministic identity for one
// page in one retirement generation. The triggering owner is deliberately not
// part of the identity: a page is reconciled once even when it cites multiple
// retiring owners.
func RetirementPageOperationIdentity(scope knowl.ScopeRef, generation string, pageID knowl.PageID) knowl.OperationIdentity {
	return knowl.OperationIdentity{
		Scope: scope, Kind: knowl.WorkSourceRetirementPage,
		Subject: string(pageID), Revision: generation, Digest: generation,
	}
}

// ValidateOperationDescriptor verifies one generic identity and descriptor.
func ValidateOperationDescriptor(identity knowl.OperationIdentity, descriptor knowl.ExecutionDescriptor) error {
	if err := validateOperationIdentity(identity); err != nil {
		return err
	}
	wantID, err := OperationIDForIdentity(identity)
	if err != nil || descriptor.OperationID != wantID || descriptor.Kind != identity.Kind ||
		descriptor.MaintenanceGeneration != "" || !validExecutionSchema(identity.Scope, descriptor.Schema) {
		return ErrExecutionDescriptorUnavailable
	}
	switch identity.Kind {
	case knowl.WorkHierarchy:
		if descriptor.Source != (knowl.AcceptedSource{}) || descriptor.Hierarchy == nil || descriptor.RetirementPage != nil ||
			descriptor.Hierarchy.SnapshotDigest != identity.Digest || descriptor.Schema.Digest != identity.Revision ||
			descriptor.Hierarchy.PlannerVersion != identity.Subject {
			return ErrExecutionDescriptorUnavailable
		}
	case knowl.WorkSourceRetirementPage:
		if descriptor.Source != (knowl.AcceptedSource{}) || descriptor.Hierarchy != nil || descriptor.RetirementPage == nil ||
			descriptor.RetirementPage.PageID != knowl.PageID(identity.Subject) ||
			descriptor.RetirementPage.RetirementGeneration != identity.Revision || identity.Digest != identity.Revision ||
			!validRetirementPageDescriptor(*descriptor.RetirementPage) {
			return ErrExecutionDescriptorUnavailable
		}
	case knowl.WorkSourceMaintenance:
		return ErrExecutionDescriptorUnavailable
	default:
		return ErrExecutionDescriptorUnavailable
	}
	return nil
}

// ValidateGenericExecutionDescriptor validates a descriptor read from durable
// storage when its original identity fields are no longer needed by callers.
func ValidateGenericExecutionDescriptor(scope knowl.ScopeRef, descriptor knowl.ExecutionDescriptor) error {
	if descriptor.Source != (knowl.AcceptedSource{}) || descriptor.MaintenanceGeneration != "" ||
		strings.TrimSpace(string(descriptor.OperationID)) == "" || !validExecutionSchema(scope, descriptor.Schema) {
		return ErrExecutionDescriptorUnavailable
	}
	var identity knowl.OperationIdentity
	switch descriptor.Kind {
	case knowl.WorkHierarchy:
		if descriptor.Hierarchy == nil || descriptor.RetirementPage != nil || !validExecutionDigest(descriptor.Hierarchy.SnapshotDigest) ||
			!validStoredText(descriptor.Hierarchy.PlannerVersion, maxPlannerVersionBytes, false) {
			return ErrExecutionDescriptorUnavailable
		}
		identity = knowl.OperationIdentity{
			Scope: scope, Kind: knowl.WorkHierarchy, Subject: descriptor.Hierarchy.PlannerVersion,
			Revision: descriptor.Schema.Digest, Digest: descriptor.Hierarchy.SnapshotDigest,
		}
	case knowl.WorkSourceRetirementPage:
		if descriptor.Hierarchy != nil || descriptor.RetirementPage == nil ||
			!validRetirementPageDescriptor(*descriptor.RetirementPage) {
			return ErrExecutionDescriptorUnavailable
		}
		identity = RetirementPageOperationIdentity(scope, descriptor.RetirementPage.RetirementGeneration, descriptor.RetirementPage.PageID)
	default:
		return ErrExecutionDescriptorUnavailable
	}
	wantID, err := OperationIDForIdentity(identity)
	if err != nil || descriptor.OperationID != wantID {
		return ErrExecutionDescriptorUnavailable
	}
	return nil
}

func validateOperationIdentity(identity knowl.OperationIdentity) error {
	if strings.TrimSpace(string(identity.Scope)) == "" || len(identity.Scope) > maxOperationScopeBytes || !utf8.ValidString(string(identity.Scope)) ||
		!utf8.ValidString(identity.Subject) || !validExecutionDigest(identity.Revision) || !validExecutionDigest(identity.Digest) {
		return ErrExecutionDescriptorUnavailable
	}
	switch identity.Kind {
	case knowl.WorkHierarchy:
		if !validStoredText(identity.Subject, maxPlannerVersionBytes, false) {
			return ErrExecutionDescriptorUnavailable
		}
	case knowl.WorkSourceRetirementPage:
		if identity.Revision != identity.Digest || !validRetirementPageID(knowl.PageID(identity.Subject)) {
			return ErrExecutionDescriptorUnavailable
		}
	default:
		return ErrExecutionDescriptorUnavailable
	}
	return nil
}

func validRetirementPageDescriptor(descriptor knowl.RetirementPageExecutionDescriptor) bool {
	if descriptor.Transfer != nil {
		owners := descriptor.Transfer.Owners
		if len(owners) == 0 || len(owners) > maxDesiredSourceOwners || owners[0] != descriptor.Owner {
			return false
		}
		for i, owner := range owners {
			if ValidateSourceOwner(owner) != nil || i > 0 && !sourceOwnerLess(owners[i-1], owner) {
				return false
			}
		}
	}
	return validRetirementPageID(descriptor.PageID) && validExecutionDigest(descriptor.RetirementGeneration) &&
		ValidateSourceOwner(descriptor.Owner) == nil
}

func validRetirementPageID(pageID knowl.PageID) bool {
	if pageID == "" || len(pageID) > maxEditPathBytes || !utf8.ValidString(string(pageID)) {
		return false
	}
	parsed, ordinary := wiki.PageIDFromPath("wiki/" + string(pageID) + ".md")
	return ordinary && parsed == pageID
}

func validExecutionSchema(scope knowl.ScopeRef, schema knowl.SchemaDocument) bool {
	if schema.Scope != scope || !validExecutionDigest(schema.Digest) || len(schema.Content) == 0 || len(schema.Content) > maxExecutionSchemaBytes {
		return false
	}
	digest := sha256.Sum256(schema.Content)
	return strings.EqualFold(schema.Digest, hex.EncodeToString(digest[:]))
}

// ValidateExecutionSchema verifies that a schema snapshot is safe to persist
// as a durable execution input.
func ValidateExecutionSchema(scope knowl.ScopeRef, schema knowl.SchemaDocument) error {
	if !validExecutionSchema(scope, schema) {
		return ErrExecutionDescriptorUnavailable
	}
	return nil
}

func validExecutionDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validOptionalGeneration(value string) bool {
	return value == "" || (value == strings.ToLower(value) && validExecutionDigest(value))
}

func validManifestRef(ref string) bool {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || strings.Contains(trimmed, `\`) || path.IsAbs(trimmed) {
		return false
	}
	cleaned := path.Clean(trimmed)
	return cleaned == trimmed && cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../")
}

// SearchIndex owns rebuildable context, text, and link projections.
type SearchIndex interface {
	SelectContext(ctx context.Context, scope knowl.ScopeRef, source knowl.SourceSummary, limits knowl.ReadLimits) ([]knowl.PageID, error)
	Search(ctx context.Context, scope knowl.ScopeRef, query string, limits knowl.ReadLimits, sources []knowl.SourceID) ([]knowl.PageReference, error)
	Links(ctx context.Context, scope knowl.ScopeRef, page knowl.PageID, limits knowl.ReadLimits) ([]knowl.LinkReference, error)
	Project(ctx context.Context, commit knowl.ContentCommit) error
	Rebuild(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error
}

// Maintainer produces structured data-only edit plans.
type Maintainer interface {
	Plan(ctx context.Context, input knowl.MaintenanceInput) (knowl.ModelEditPlan, error)
}

// HierarchyMaintainer produces a structured semantic catalog graph. The
// application remains responsible for graph validation and Markdown rendering.
type HierarchyMaintainer interface {
	PlanHierarchy(ctx context.Context, input knowl.HierarchyInput) (knowl.HierarchyModelPlan, error)
}

// ScopeAuthorizer enforces the host's trusted scope boundary.
type ScopeAuthorizer interface {
	Authorize(ctx context.Context, scope knowl.ScopeRef, operation OperationKind) error
}

// OperationKind identifies the policy operation being authorized.
type OperationKind string

const (
	OperationRead   OperationKind = "read"
	OperationWrite  OperationKind = "write"
	OperationReview OperationKind = "review"
)

// MaintenanceRequestSizer declares a pure, finite source request budget and
// measures the same representation that Plan will send, including its wrapper.
// Capacity and format identity are captured once before durable reservation.
// Implementations must not initialize providers, download, or infer here.
// A maintainer without this port assumes only the shared JSON envelope; custom
// wrappers must implement it to cover the complete current request.
type MaintenanceRequestSizer interface {
	RequestBudget() knowl.MaintenanceRequestBudget
	RequestBytes(ctx context.Context, input knowl.MaintenanceInput) (int, error)
}

// ApplyCoordinator orders accepted-source ownership, canonical commits, and
// full projection publication. Standalone services may omit it; a Host shares
// one coordinator between every supported publisher and finalization fence.
type ApplyCoordinator interface {
	Acquire(ctx context.Context) (release func(), err error)
}

// ScopedApplyCoordinator allows one host coordinator to serialize publishers
// per durable scope without serializing independent scopes.
type ScopedApplyCoordinator interface {
	AcquireScope(ctx context.Context, scope knowl.ScopeRef) (release func(), err error)
}

func acquireApplyScope(ctx context.Context, coordinator ApplyCoordinator, scope knowl.ScopeRef) (func(), error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	if coordinator == nil {
		return func() {}, nil
	}
	if scoped, ok := coordinator.(ScopedApplyCoordinator); ok {
		return scoped.AcquireScope(ctx, scope)
	}
	return coordinator.Acquire(ctx)
}
