package app

import (
	"context"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// ClassifyCitations reads immutable evidence outside the inventory transaction.
// The consumer must revalidate Batch.Version in its write transaction.
func ClassifyCitations(ctx context.Context, reader citation.Reader, content RetirementContentReader, scope knowl.ScopeRef, old knowl.SourceOwner, refs []citation.Occurrence) (citation.Batch, error) {
	if err := ctx.Err(); err != nil {
		return citation.Batch{}, err
	}
	inventory, err := reader.SuccessorInventory(ctx, scope, old)
	if err != nil {
		return citation.Batch{}, err
	}
	v := inventory.Version
	batch := citation.Batch{Decisions: make(map[citation.Occurrence]citation.Decision, len(refs))}
	byID := make(map[knowl.DocumentID]int)
	byDigest := make(map[string]int)
	trusted := v.Scope == scope && v.Predecessor == old && v.CurrentRun != "" && v.AcceptedRun != ""
	for i, head := range inventory.Heads {
		id := head.SourceDocument.DocumentID
		if _, duplicate := byID[id]; duplicate || !citationOwner(head, scope, v.Successor) {
			trusted = false
			break
		}
		byID[id] = i
		digest := head.Version.Digest
		if _, seen := byDigest[digest]; seen {
			byDigest[digest] = -1
		} else {
			byDigest[digest] = i
		}
	}
	if !trusted {
		for _, key := range refs {
			batch.Decisions[key] = citation.Decision{Outcome: citation.Blocked}
		}
		if err := ctx.Err(); err != nil {
			return citation.Batch{}, err
		}
		return batch, nil
	}
	cache := map[string]citation.Decision{}
	for _, key := range refs {
		if err := ctx.Err(); err != nil {
			return citation.Batch{}, err
		}
		decision, known := cache[key.Ref]
		if !known {
			decision = classifyCitation(ctx, content, inventory, key.Ref, byID, byDigest)
			cache[key.Ref] = decision
		}
		batch.Decisions[key] = decision
	}
	current, err := reader.SuccessorInventory(ctx, scope, old)
	if err != nil {
		return citation.Batch{}, err
	}
	if err := ctx.Err(); err != nil {
		return citation.Batch{}, err
	}
	if current.Version != v {
		return citation.Batch{}, ErrSourceLifecycleConflict
	}
	batch.Version = v
	batch.Current = make(map[knowl.DocumentID]knowl.AcceptedSource, len(byID))
	for id, i := range byID {
		batch.Current[id] = inventory.Heads[i]
	}
	for from, to := range inventory.Renames {
		if _, exists := byID[from]; !exists {
			if i, ok := byID[to]; ok {
				batch.Current[from] = inventory.Heads[i]
			}
		}
	}
	return batch, nil
}

func classifyCitation(ctx context.Context, content RetirementContentReader, inventory citation.Inventory, ref string, byID map[knowl.DocumentID]int, byDigest map[string]int) citation.Decision {
	blocked := citation.Decision{Outcome: citation.Blocked}
	v := inventory.Version
	original, ok := citationEvidence(ctx, content, v.Scope, v.Predecessor, ref)
	if !ok {
		return blocked
	}
	i, present := byID[original.SourceDocument.DocumentID]
	outcome := citation.Exact
	if target, mapped := inventory.Renames[original.SourceDocument.DocumentID]; !present && mapped {
		i, present = byID[target]
		if !present {
			return citation.Decision{Outcome: citation.Missing}
		}
		outcome = citation.Rename
	}
	if !present {
		var found bool
		i, found = byDigest[original.Version.Digest]
		if !found {
			return citation.Decision{Outcome: citation.Missing}
		}
		if i < 0 {
			return citation.Decision{Outcome: citation.Ambiguous}
		}
		outcome = citation.Rename
	} else if inventory.Heads[i].Version.Digest != original.Version.Digest {
		outcome = citation.Changed
	}
	head := inventory.Heads[i]
	selected, ok := citationEvidence(ctx, content, v.Scope, v.Successor, SourceRefKey(head))
	if !ok || selected != head {
		return blocked
	}
	return citation.Decision{Outcome: outcome, Selected: head}
}

func citationOwner(source knowl.AcceptedSource, scope knowl.ScopeRef, owner knowl.SourceOwner) bool {
	return source.Scope == scope && source.Source.Adapter == string(owner.Adapter) && source.SourceDocument.SourceID == owner.SourceID && ValidateAcceptedSourceDescriptor(source) == nil
}

func citationEvidence(ctx context.Context, content RetirementContentReader, scope knowl.ScopeRef, owner knowl.SourceOwner, ref string) (knowl.AcceptedSource, bool) {
	sources, err := content.ResolveAcceptedSources(ctx, scope, []string{ref})
	source := sources[ref]
	if err != nil || !citationOwner(source, scope, owner) || !SourceRefMatches(ref, source) {
		return knowl.AcceptedSource{}, false
	}
	raw, err := content.ReadSource(ctx, source, knowl.ReadLimits{})
	return source, err == nil && digestHierarchyBytes(raw) == source.Version.Digest
}
