package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type transferStore interface {
	citation.Reader
	SaveTransferProgress(ctx context.Context, before knowl.SourceLifecycle, version citation.Version, cursor string, matches int64, complete bool) error
}

func transferDescriptor(scope knowl.ScopeRef, page CanonicalPageProvenance, versions []citation.Version) knowl.RetirementPageExecutionDescriptor {
	// The operation identifies verified content. Each authorization still
	// fences against the complete live run version.
	versions = slices.Clone(versions)
	owners := make([]knowl.SourceOwner, len(versions))
	for i, v := range versions {
		owners[i] = v.Predecessor
		versions[i].CurrentRun = ""
		versions[i].ContentGeneration = ""
		versions[i].CandidateDigest = ""
		versions[i].Checkpoint = ""
	}
	encoded, _ := json.Marshal([]any{"knowl.transfer.v2", scope, page.ID, page.Digest, page.SourceRefs, versions})
	fingerprint := sha256.Sum256(encoded)
	return knowl.RetirementPageExecutionDescriptor{PageID: page.ID, Owner: owners[0], RetirementGeneration: hex.EncodeToString(fingerprint[:]), Transfer: &knowl.TransferPage{Owners: owners}}
}

func transferVersions(ctx context.Context, reader citation.Reader, scope knowl.ScopeRef, owners []knowl.SourceOwner) ([]citation.Version, error) {
	versions := make([]citation.Version, 0, len(owners))
	seen := map[knowl.SourceOwner]bool{}
	for _, owner := range owners {
		if seen[owner] {
			continue
		}
		seen[owner] = true
		inventory, err := reader.SuccessorInventory(ctx, scope, owner)
		if err != nil {
			return nil, err
		}
		if inventory.Version.CurrentRun != "" {
			versions = append(versions, inventory.Version)
		}
	}
	sort.Slice(versions, func(i, j int) bool { return sourceOwnerLess(versions[i].Predecessor, versions[j].Predecessor) })
	return versions, nil
}

func (c *SourceRetirementCoordinator) advanceTransfer(ctx context.Context, state knowl.SourceLifecycle, result SourceRetirementAdvanceResult) (SourceRetirementAdvanceResult, error) {
	store, ok := c.lifecycles.(transferStore)
	if !ok {
		return result, nil
	}
	inv, err := store.SuccessorInventory(ctx, state.Scope, state.Owner)
	if err != nil || inv.Version.CurrentRun == "" {
		result.BlockerCode = CitationSourceAuthorityChangedCode
		return result, err
	}
	release, err := acquireApplyScope(ctx, c.applyCoordinator, c.scope)
	if err != nil {
		return result, err
	}
	defer release()
	reset := func() error { return store.SaveTransferProgress(ctx, state, inv.Version, "", 0, false) }
	if state.ScanComplete {
		if state.ScanRoundMatches > 0 {
			progress, err := c.operationProgress(ctx, state)
			if err != nil {
				return result, err
			}
			// Historical failures may have been superseded by a successful rebuild.
			if progress.Operations.Failed > 0 {
				if reader, ok := store.(TransferStatusReader); ok {
					latest, e := reader.TransferStatus(ctx, c.scope, state.Owner, true, c.projection)
					if e != nil {
						return result, e
					}
					if len(latest) == 1 && latest[0].Blocked == 0 && latest[0].Unknown == 0 {
						progress.Operations.Failed = 0
					}
				}
			}
			if blocker := retirementOperationBlocker(progress.Operations); blocker != "" {
				result.BlockerCode = blocker
				return result, nil
			}
		}

		result.VerificationRestarted = true
		return result, reset()
	}
	page, err := c.provenance.PageProvenance(ctx, c.scope, state.Owner, CanonicalProvenanceCursor(state.ScanCursor), c.limits)
	if errors.Is(err, ErrCanonicalProvenanceRestart) {
		return result, reset()
	}
	if err != nil {
		return result, err
	}
	if !page.EOF && page.NextCursor == "" {
		return result, ErrCanonicalProvenanceCursor
	}
	for _, item := range page.Items {
		versions, readErr := transferVersions(ctx, store, c.scope, item.Owners)
		if readErr != nil {
			return result, readErr
		}
		if !slices.Contains(versions, inv.Version) {
			result.BlockerCode = CitationSourceAuthorityChangedCode
			return result, nil
		}
		service, ok := c.pages.(*RetirementPageService)
		if !ok {
			return result, ErrSourceLifecycleInvalid
		}
		if err := service.reserveTransfer(ctx, state.Scope, item, versions); err != nil {
			return result, err
		}
		result.Reserved++
	}
	result.DiscoveryEOF = page.EOF
	matches := state.ScanRoundMatches + int64(len(page.Items))
	if matches != 0 {
		result.BlockerCode = RetirementReferencesRemainCode
	}
	if page.EOF && !page.Authoritative {
		return result, reset()
	}
	err = store.SaveTransferProgress(ctx, state, inv.Version, string(page.NextCursor), matches, page.EOF)
	if errors.Is(err, ErrRetirementWorkPending) {
		result.BlockerCode = RetirementWorkPendingCode
		return result, nil
	}
	if err == nil && matches == 0 && page.EOF {
		if state.State == knowl.SourceLifecycleSuperseded {
			result.State = knowl.SourceLifecycleRetiring
		} else {
			result.State = knowl.SourceLifecycleDeleted
			result.Finalized = true
		}
	}
	return result, err
}

func (s *RetirementPageService) reserveTransfer(ctx context.Context, scope knowl.ScopeRef, item CanonicalPageProvenance, versions []citation.Version) error {
	schema, err := s.content.Schema(ctx, scope)
	if err != nil {
		return err
	}
	payload := transferDescriptor(scope, item, versions)
	identity := RetirementPageOperationIdentity(scope, payload.RetirementGeneration, item.ID)
	id, err := OperationIDForIdentity(identity)
	if err != nil {
		return err
	}
	_, err = s.operations.ReserveOperation(ctx, identity, knowl.ExecutionDescriptor{Kind: identity.Kind, OperationID: id, Schema: schema, RetirementPage: &payload})
	return err
}

type transferClaimStore interface {
	citation.Reader
	FenceTransfer(ctx context.Context, claim knowl.WorkClaim, versions []citation.Version, stale bool) error
}

// CheckTransferClaim verifies an exclusive claim against the canonical page.
// A stale received reservation is settled as a no-op. Publication must repeat
// verification under the writer lock, never reuse an earlier authorization.
func (s *RetirementPageService) CheckTransferClaim(ctx context.Context, claim knowl.WorkClaim) error {
	d := claim.Descriptor
	scope := d.Schema.Scope
	payload := d.RetirementPage
	if payload == nil || payload.Transfer == nil || claim.Operation.ID != d.OperationID || ValidateGenericExecutionDescriptor(scope, d) != nil {
		return ErrExecutionDescriptorUnavailable
	}
	store, ok := s.lifecycles.(transferClaimStore)
	if !ok || s.applyCoordinator == nil {
		return ErrSourceLifecycleInvalid
	}
	release, err := acquireApplyScope(ctx, s.applyCoordinator, scope)
	if err != nil {
		return err
	}
	defer release()
	pages, err := s.content.ReadPages(ctx, scope, []knowl.PageID{payload.PageID}, s.planner.readLimits)
	if err != nil {
		return err
	}
	if len(pages) > 1 || len(pages) == 1 && pages[0].ID != payload.PageID {
		return ErrRetirementPlanInvalid
	}
	versions, err := transferVersions(ctx, store, scope, payload.Transfer.Owners)
	if err != nil {
		return err
	}
	// Missing proof may be temporary during a refresh. Keep the reservation
	// until verified evidence establishes whether the page is stale.
	if len(versions) != len(payload.Transfer.Owners) {
		return ErrSourceLifecycleConflict
	}
	stale := len(pages) == 0
	if !stale {
		p := pages[0]
		actual := transferDescriptor(scope, CanonicalPageProvenance{ID: p.ID, Digest: p.Digest, SourceRefs: p.SourceRefs}, versions)
		stale = actual.RetirementGeneration != payload.RetirementGeneration
	}
	if err := store.FenceTransfer(ctx, claim, versions, stale); err != nil {
		return err
	}
	if stale {
		return ErrRetirementPageStale
	}
	return nil
}
