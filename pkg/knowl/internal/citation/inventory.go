// Package citation defines the private handoff between stores and citation matching.
package citation

import (
	"context"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type Version struct {
	Scope                                                       knowl.ScopeRef
	Predecessor, Successor                                      knowl.SourceOwner
	BindingGeneration, AuthorityEpoch                           uint64
	AuthorityGeneration, ConfigDigest                           string
	AcceptedRun, CurrentRun                                     knowl.SyncRunID
	ContentGeneration, CandidateDigest, Checkpoint, HeadsDigest string
}

type Inventory struct {
	Renames map[knowl.DocumentID]knowl.DocumentID
	Version Version
	Heads   []knowl.AcceptedSource
}

type Reader interface {
	// A zero inventory means the handoff or latest complete scan cannot be verified.
	SuccessorInventory(ctx context.Context, scope knowl.ScopeRef, old knowl.SourceOwner) (Inventory, error)
}

type Occurrence struct {
	Page     knowl.PageID
	Position int
	Ref      string
}

type Outcome string

const (
	Blocked   Outcome = "blocked"
	Exact     Outcome = "exact"
	Changed   Outcome = "changed"
	Rename    Outcome = "rename"
	Missing   Outcome = "missing"
	Ambiguous Outcome = "ambiguous"
)

type Decision struct {
	Outcome Outcome
	// Only Exact and Rename permit transfer. Changed requires reassessment
	// against this exact revision. All other outcomes retain the original.
	Selected knowl.AcceptedSource
}

// A Batch is transient. Before applying any decision, hold the authority
// and source write locks and call supersession.CheckVersion in that same
// transaction. A conflict invalidates every decision, including unchanged
// references. Discard the batch and classify again from a fresh inventory.
type Batch struct {
	Current   map[knowl.DocumentID]knowl.AcceptedSource
	Version   Version
	Decisions map[Occurrence]Decision
}

// Counts is replaced under the live claim, then credited at acknowledgement.
type Counts struct {
	Generation                                  uint64
	Exact, Rename, Changed, Unresolved, Retries int
}
