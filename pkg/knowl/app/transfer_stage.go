package app

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type transferPublisher interface {
	citation.Reader
	PublishTransfer(ctx context.Context, claim knowl.WorkClaim, versions []citation.Version, digest string, stale bool, write func() error) error
}

// proof binds the selected immutable revisions to a page and transfer generation.
// An identical sync may rotate the run ID. The live run is fenced separately.
func (d *transferDraft) proof(generation string) string {
	data, _ := json.Marshal([]any{generation, d.page.Digest, d.page.SourceRefs, d.replacements, d.changed})
	return digestHierarchyBytes(data)
}

// PublishTransferStage is called only under the scope writer lock after ruling
// out a commit receipt. It never calls the model or reacquires the scope lock.
func PublishTransferStage(ctx context.Context, reader SourceLifecycleReader, content RetirementContentReader, claim knowl.WorkClaim, stage knowl.StagedChange, inspect, write func() error) error {
	store, ok := reader.(transferPublisher)
	d := claim.Descriptor
	r := stage.Retirement
	payload := d.RetirementPage
	if !ok || inspect == nil || write == nil || payload == nil || payload.Transfer == nil || ValidateGenericExecutionDescriptor(d.Schema.Scope, d) != nil || ValidateRetirementPlanContext(r) != nil || r.TransferProof == "" || r.Scope != d.Schema.Scope || r.PageID != payload.PageID || stage.OperationID != string(d.OperationID) || !slices.Equal(stage.Files, []string{r.PagePath}) {
		return ErrRetirementPlanInvalid
	}
	versions, err := transferVersions(ctx, store, r.Scope, payload.Transfer.Owners)
	if err != nil {
		return err
	}
	if len(versions) != len(payload.Transfer.Owners) {
		return ErrSourceLifecycleConflict
	}
	pages, err := content.ReadPages(ctx, r.Scope, []knowl.PageID{r.PageID}, DefaultReadLimits())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	stale := len(pages) == 0
	if !stale {
		p := pages[0]
		actual := transferDescriptor(r.Scope, CanonicalPageProvenance{ID: p.ID, Digest: p.Digest, SourceRefs: p.SourceRefs}, versions)
		stale = actual.RetirementGeneration != payload.RetirementGeneration
		if !stale {
			draft, err := planTransfer(ctx, store, content, r.Scope, p, payload.Transfer.Owners)
			if err != nil {
				return err
			}
			if !slices.Equal(r.TransferRefs, draft.refs) || !slices.Equal(versions, draft.versions) || r.TransferProof != draft.proof(actual.RetirementGeneration) || p.Digest != r.PageDigest {
				return ErrSourceLifecycleConflict
			}
		}
	}
	if !stale {
		if err := inspect(); err != nil {
			return err
		}
	}
	if err := store.PublishTransfer(ctx, claim, versions, stage.Digest, stale, write); err != nil {
		return err
	}
	if stale {
		return ErrRetirementPageStale
	}
	return nil
}
