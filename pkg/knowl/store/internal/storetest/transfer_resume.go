package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

var errTransferInterrupted = errors.New("interrupted before progress")

// Two independent workers reach the durable insert together. Both lose the
// response, so the next coordinator must recover from the operation alone.
type interruptedReservations struct {
	app.OperationStore
	arrived chan struct{}
	release chan struct{}
}

func (s interruptedReservations) ReserveOperation(ctx context.Context, identity knowl.OperationIdentity, d knowl.ExecutionDescriptor) (app.OperationReservation, error) {
	s.arrived <- struct{}{}
	select {
	case <-ctx.Done():
		return app.OperationReservation{}, ctx.Err()
	case <-s.release:
	}
	result, err := s.OperationStore.ReserveOperation(ctx, identity, d)
	if err != nil {
		return result, err
	}
	return result, errTransferInterrupted
}

func interruptTransfers(t *testing.T, h SourceLifecycleHarness, w *transferWorkspace, owners []knowl.SourceOwner) {
	t.Helper()
	scope := w.schema.Scope
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	results := make(chan error, 2)
	for i, store := range []app.SourceLifecycleStore{h.Store, h.OpenPeer(t)} {
		ops := interruptedReservations{OperationStore: store.(app.OperationStore), arrived: arrived, release: release}
		pages, err := app.NewRetirementPageService(w, ops, struct{ app.SearchIndex }{}, store, struct{ app.RetirementCommitter }{}, nil, app.RetirementPageOptions{ApplyCoordinator: w})
		if err != nil {
			t.Fatal(err)
		}
		c, err := app.NewSourceRetirementCoordinator(app.SourceRetirementCoordinatorDependencies{Scope: scope, Lifecycles: store, Provenance: w, Pages: pages, Operations: store.(app.RetirementOperationStore), Projection: w, ApplyCoordinator: w})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, err := c.AdvanceOwner(t.Context(), owners[i]); results <- err }()
	}
	timer := time.After(10 * time.Second)
	for range 2 {
		select {
		case <-arrived:
		case err := <-results:
			close(release)
			t.Fatalf("reservation stopped early: %v", err)
		case <-timer:
			close(release)
			t.Fatal("reservation timeout")
		}
	}
	close(release)
	for range 2 {
		if err := <-results; !errors.Is(err, errTransferInterrupted) {
			t.Errorf("before cursor: %v", err)
		}
	}
	for _, owner := range owners {
		if got := requireLifecycle(t, t.Context(), h.Store, scope, owner); got.ScanCursor != "" || got.ScanRoundMatches != 0 {
			t.Fatal("progress persisted after interrupted reservation")
		}
	}
}
