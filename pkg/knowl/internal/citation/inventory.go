// Package citation defines the private handoff between stores and citation matching.
package citation

import (
	"context"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type Version struct {
	Scope                                          knowl.ScopeRef
	Predecessor, Successor                         knowl.SourceOwner
	BindingGeneration, AuthorityEpoch              uint64
	AuthorityGeneration, ConfigDigest              string
	AcceptedRun, CurrentRun                        knowl.SyncRunID
	ContentGeneration, CandidateDigest, Checkpoint string
}

type Inventory struct {
	Version Version
	Heads   []knowl.AcceptedSource
}

type Reader interface {
	// A zero inventory means the handoff or latest complete scan cannot be verified.
	SuccessorInventory(context.Context, knowl.ScopeRef, knowl.SourceOwner) (Inventory, error)
}
