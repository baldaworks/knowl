package app

import (
	"context"
	"errors"
	"slices"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

type transferCommitter interface {
	RunTransferApply(ctx context.Context, staged knowl.StagedChange, claim knowl.WorkClaim, prepare func(context.Context) (bool, error), complete func(context.Context, knowl.ContentCommit) error) (knowl.ContentCommit, error)
}

type transferOutcomes struct {
	OperationStore
	claim   knowl.WorkClaim
	content RetirementContentReader
}

func (o transferOutcomes) CommitOutcome(ctx context.Context, id knowl.OperationID, commit knowl.ContentCommit) error {
	store, ok := o.OperationStore.(interface {
		CommitTransferOutcome(ctx context.Context, claim knowl.WorkClaim, commit knowl.ContentCommit, resolved []knowl.SourceOwner) error
	})
	if !ok || id != o.claim.Operation.ID {
		return ErrExecutionDescriptorUnavailable
	}
	owners, err := o.resolved(ctx, commit)
	if err != nil {
		return err
	}
	return store.CommitTransferOutcome(ctx, o.claim, commit, owners)
}

func (s *RetirementPageService) transferPlan(ctx context.Context, claim knowl.WorkClaim) (knowl.ValidatedEditPlan, error) {
	d := claim.Descriptor
	scope := d.Schema.Scope
	payload := d.RetirementPage
	var empty knowl.ValidatedEditPlan
	if err := s.CheckTransferClaim(ctx, claim); err != nil {
		return empty, err
	}
	schema, err := s.content.Schema(ctx, scope)
	if err != nil || schema.Digest != d.Schema.Digest {
		return empty, errors.Join(ErrRetirementPageStale, err)
	}
	pages, err := s.content.ReadPages(ctx, scope, []knowl.PageID{payload.PageID}, s.planner.readLimits)
	if err != nil || len(pages) != 1 {
		return empty, errors.Join(ErrRetirementPageStale, err)
	}
	page := pages[0]
	draft, err := planTransfer(ctx, s.lifecycles.(citation.Reader), s.content, scope, page, payload.Transfer.Owners)
	if draft == nil {
		return empty, err
	}
	preimage := CanonicalPageProvenance{ID: page.ID, Digest: page.Digest, SourceRefs: page.SourceRefs}
	if transferDescriptor(scope, preimage, draft.versions).RetirementGeneration != payload.RetirementGeneration {
		return empty, ErrSourceLifecycleConflict
	}
	recorder, ok := s.lifecycles.(interface {
		RecordCounts(ctx context.Context, claim knowl.WorkClaim, versions []citation.Version, counts []citation.Counts) error
	})
	if !ok {
		return empty, ErrExecutionDescriptorUnavailable
	}
	if e := recorder.RecordCounts(ctx, claim, draft.versions, draft.counts); e != nil {
		return empty, e
	}
	if err != nil {
		return empty, err
	}
	v := draft.versions[0]
	r := &knowl.RetirementPlanContext{Scope: scope, PageID: page.ID, PagePath: page.Path, PageDigest: page.Digest, AuthorityGeneration: v.AuthorityGeneration, AuthorityEpoch: v.AuthorityEpoch, TransferRefs: slices.Clone(draft.refs), TransferProof: draft.proof(payload.RetirementGeneration)}
	for _, o := range payload.Transfer.Owners {
		state, err := s.lifecycles.SourceLifecycle(ctx, scope, o)
		if err != nil || state.AuthorityEpoch != v.AuthorityEpoch || state.AuthorityGeneration != v.AuthorityGeneration || (state.State != knowl.SourceLifecycleSuperseded && state.State != knowl.SourceLifecycleRetiring) {
			return empty, errors.Join(ErrRetirementLifecycleConflict, err)
		}
		r.Owners = append(r.Owners, knowl.RetirementOwnerAuthority{Owner: o, ConfigDigest: state.ConfigDigest, RecoveryProofDigest: state.RecoveryProofDigest, RetirementGeneration: state.RetirementGeneration, RetirementEpoch: state.RetirementEpoch})
	}
	if err := ValidateRetirementPlanContext(r); err != nil {
		return empty, err
	}
	body, err := s.planner.reviewTransfer(ctx, draft, schema)
	if err != nil {
		return empty, err
	}
	raw, err := draft.render(body)
	if err != nil {
		return empty, err
	}
	refs := wiki.SourceRefs(string(raw))
	if !slices.Equal(refs, draft.refs) || len(refs) > s.planner.planLimits.MaxSourceRefs || len(raw) > s.planner.planLimits.MaxFileBytes {
		return empty, ErrRetirementPlanInvalid
	}
	if err := s.CheckTransferClaim(ctx, claim); err != nil {
		return empty, err
	}
	return knowl.ValidatedEditPlan{OperationID: string(d.OperationID), Scope: scope, SchemaDigest: schema.Digest, Retirement: r, SourceRefs: refs, Edits: []knowl.FileEdit{{Path: page.Path, Action: knowl.SourceMutationWrite, ExpectedDigest: page.Digest, Content: raw}}}, nil
}

// PublishTransferStage verified that each claimed predecessor was present.
// After projection only owners absent from the entire resulting page qualify.
func (o transferOutcomes) resolved(ctx context.Context, c knowl.ContentCommit) ([]knowl.SourceOwner, error) {
	d := o.claim.Descriptor
	if c.OperationID != string(d.OperationID) || c.Snapshot.Scope != d.Schema.Scope {
		return nil, nil
	}
	for _, p := range c.Snapshot.Pages {
		if p.ID != d.RetirementPage.PageID || !slices.Contains(c.Files, p.Path) || len(p.SourceRefs) == 0 || p.Digest == "" {
			continue
		}
		sources, err := o.content.ResolveAcceptedSources(ctx, c.Snapshot.Scope, p.SourceRefs)
		if err != nil {
			return nil, err
		}
		retained := map[knowl.SourceOwner]bool{}
		for _, ref := range p.SourceRefs {
			s, ok := sources[ref]
			if !ok || s.Scope != c.Snapshot.Scope || ValidateAcceptedSourceDescriptor(s) != nil || !SourceRefMatches(ref, s) {
				return nil, nil
			}
			retained[knowl.SourceOwner{Adapter: knowl.SourceAdapterID(s.Source.Adapter), SourceID: s.SourceDocument.SourceID}] = true
		}
		var resolved []knowl.SourceOwner
		for _, owner := range d.RetirementPage.Transfer.Owners {
			if !retained[owner] {
				resolved = append(resolved, owner)
			}
		}
		return resolved, nil
	}
	return nil, nil
}
