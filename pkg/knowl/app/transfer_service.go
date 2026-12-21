package app

import (
	"context"
	"errors"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

type transferCommitter interface {
	RunTransferApply(ctx context.Context, staged knowl.StagedChange, claim knowl.WorkClaim, prepare func(context.Context) (bool, error), complete func(context.Context, knowl.ContentCommit) error) (knowl.ContentCommit, error)
}

type transferOutcomes struct {
	OperationStore
	claim knowl.WorkClaim
}

func (o transferOutcomes) CommitOutcome(ctx context.Context, id knowl.OperationID, commit knowl.ContentCommit) error {
	store, ok := o.OperationStore.(interface {
		CommitTransferOutcome(ctx context.Context, claim knowl.WorkClaim, commit knowl.ContentCommit) error
	})
	if !ok || id != o.claim.Operation.ID {
		return ErrExecutionDescriptorUnavailable
	}
	return store.CommitTransferOutcome(ctx, o.claim, commit)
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
	if err != nil {
		return empty, err
	}
	preimage := CanonicalPageProvenance{ID: page.ID, Digest: page.Digest, SourceRefs: page.SourceRefs}
	if transferDescriptor(scope, preimage, draft.versions).RetirementGeneration != payload.RetirementGeneration {
		return empty, ErrSourceLifecycleConflict
	}
	v := draft.versions[0]
	r := &knowl.RetirementPlanContext{Scope: scope, PageID: page.ID, PagePath: page.Path, PageDigest: page.Digest, AuthorityGeneration: v.AuthorityGeneration, AuthorityEpoch: v.AuthorityEpoch, TransferProof: draft.proof(payload.RetirementGeneration)}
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
	if len(refs) != len(page.SourceRefs) || len(refs) > s.planner.planLimits.MaxSourceRefs || len(raw) > s.planner.planLimits.MaxFileBytes {
		return empty, ErrRetirementPlanInvalid
	}
	if err := s.CheckTransferClaim(ctx, claim); err != nil {
		return empty, err
	}
	return knowl.ValidatedEditPlan{OperationID: string(d.OperationID), Scope: scope, SchemaDigest: schema.Digest, Retirement: r, SourceRefs: refs, Edits: []knowl.FileEdit{{Path: page.Path, Action: knowl.SourceMutationWrite, ExpectedDigest: page.Digest, Content: raw}}}, nil
}
