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
	owners := make([]knowl.SourceOwner, len(versions))
	for i, v := range versions {
		owners[i] = v.Predecessor
	}
	encoded, _ := json.Marshal([]any{"knowl.transfer.v1", scope, page.ID, page.Digest, page.SourceRefs, versions})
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
	return result, store.SaveTransferProgress(ctx, state, inv.Version, string(page.NextCursor), matches, page.EOF)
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
