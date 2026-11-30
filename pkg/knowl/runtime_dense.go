package knowl

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

type durableProjector interface {
	PrepareDenseTarget(ctx context.Context, snapshot domain.WorkspaceSnapshot) error
	RepairDenseTarget(ctx context.Context, scope domain.ScopeRef, snapshot func(context.Context, domain.ScopeRef) (domain.WorkspaceSnapshot, error)) error
	DenseTargetReady(ctx context.Context, scope domain.ScopeRef) (bool, error)
	DenseServingReady(ctx context.Context, scope domain.ScopeRef) (bool, error)
	DenseTargetGeneration(ctx context.Context, scope domain.ScopeRef) (int64, error)
	ProcessDenseBatch(ctx context.Context, scope domain.ScopeRef) (bool, error)
	PublishDenseTarget(ctx context.Context, scope domain.ScopeRef, generation int64) (bool, error)
	CleanupDenseBatch(ctx context.Context, scope domain.ScopeRef) (bool, error)
	DrainDenseTarget(ctx context.Context, scope domain.ScopeRef, generation int64) error
}

// One host worker shares provider capacity fairly among configured scopes.
// Committed targets are authoritative. Notifications only avoid polling delay.
type denseScheduler struct {
	index         durableProjector
	snapshot      func(context.Context, domain.ScopeRef) (domain.WorkspaceSnapshot, error)
	mu            sync.Mutex
	dirty         map[domain.ScopeRef]uint64
	retrySequence uint64
	foreground    sync.WaitGroup
	lifetime      context.Context
	stopped       bool
	scopes        []domain.ScopeRef
	wake          chan domain.ScopeRef
	strict        bool
	timeout       time.Duration
	cancel        context.CancelFunc
	done          chan struct{}
}

func (s *denseScheduler) signal(scope domain.ScopeRef) {
	select {
	case s.wake <- scope:
	default:
	}
}

// A canonical commit can survive a failed SQL transaction. Keep that scope
// dirty until a fenced read of its latest canonical snapshot has been stored.
// Startup independently compares all scopes, including after a process crash.
func (s *denseScheduler) retry(scope domain.ScopeRef) {
	s.mu.Lock()
	s.retrySequence++
	s.dirty[scope] = s.retrySequence
	s.mu.Unlock()
	s.signal(scope)
}

func (s *denseScheduler) repair(ctx context.Context, scope domain.ScopeRef) error {
	s.mu.Lock()
	version := s.dirty[scope]
	s.mu.Unlock()
	if version == 0 {
		return nil
	}
	if err := s.index.RepairDenseTarget(ctx, scope, s.snapshot); err != nil {
		return err
	}
	s.mu.Lock()
	if s.dirty[scope] == version {
		delete(s.dirty, scope)
	}
	s.mu.Unlock()
	return nil
}

func (s *denseScheduler) start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.lifetime = ctx
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		s.run(ctx)
		s.foreground.Wait()
	}()
}

const projectionPoll = 2 * time.Second
const projectionBackoffLimit = 30 * time.Second

type denseSchedule struct {
	after   time.Time
	backoff time.Duration
	reason  domain.RetrievalFailure
}

func (s *denseScheduler) run(ctx context.Context) {
	scheduled := make(map[domain.ScopeRef]denseSchedule, len(s.scopes))
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		wait := projectionPoll
		for _, scope := range s.scopes {
			if ctx.Err() != nil {
				return
			}
			state := scheduled[scope]
			if !time.Now().Before(state.after) {
				turn, cancel := context.WithTimeout(ctx, s.timeout)
				progress, err := s.step(turn, scope)
				cancel()
				switch {
				case ctx.Err() != nil:
					return
				case err != nil:
					reason := domain.RetrievalUnavailable
					var classified *app.EmbeddingError
					if errors.As(err, &classified) && app.ValidRetrievalFailure(classified.Code) {
						reason = classified.Code
					}
					if reason != state.reason {
						slog.Warn("Knowl dense projection pending", "scope", scope, "reason", reason)
					}
					state.reason = reason
					state.backoff = min(projectionBackoffLimit, max(time.Second, 2*state.backoff))
					// Jitter staggers retries when multiple hosts share the provider.
					delay := state.backoff/2 + time.Duration(rand.Int64N(int64(state.backoff/2))) //nolint:gosec // scheduling jitter only
					state.after = time.Now().Add(delay)
				case progress:
					state = denseSchedule{}
				default:
					state = denseSchedule{after: time.Now().Add(projectionPoll)}
				}
				scheduled[scope] = state
			}
			wait = min(wait, max(0, time.Until(state.after)))
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case scope := <-s.wake:
			// Frequent commits should wake idle scopes without overrunning a failed provider.
			if state := scheduled[scope]; state.backoff == 0 {
				delete(scheduled, scope)
			}
		case <-timer.C:
		}
	}
}

func (s *denseScheduler) step(ctx context.Context, scope domain.ScopeRef) (bool, error) {
	if err := s.repair(ctx, scope); err != nil {
		return false, err
	}
	ready, err := s.index.DenseTargetReady(ctx, scope)
	if err != nil {
		return false, err
	}
	if !ready {
		generation, err := s.index.DenseTargetGeneration(ctx, scope)
		if err != nil {
			return false, err
		}
		progress, err := s.index.ProcessDenseBatch(ctx, scope)
		if err != nil {
			return false, err
		}
		if progress {
			// One bounded GC turn also prevents obsolete revisions accumulating during steady ingest.
			_, err = s.index.CleanupDenseBatch(ctx, scope)
			return true, err
		}
		if _, err = s.index.PublishDenseTarget(ctx, scope, generation); err != nil {
			return false, err
		}
	}
	return s.index.CleanupDenseBatch(ctx, scope)
}

func (s *denseScheduler) drain(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return ErrHostClosed
	}
	s.foreground.Add(1)
	s.mu.Unlock()
	defer s.foreground.Done()
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	stopCancellation := context.AfterFunc(s.lifetime, cancel)
	defer stopCancellation()
	for _, scope := range s.scopes {
		if err := s.repair(ctx, scope); err != nil {
			return err
		}
		generation, err := s.index.DenseTargetGeneration(ctx, scope)
		if err != nil {
			return err
		}
		if err = s.index.DrainDenseTarget(ctx, scope, generation); err != nil {
			return err
		}
	}
	return nil
}

func (s *denseScheduler) strictReady(scope domain.ScopeRef) bool {
	if s == nil || !s.strict {
		return true
	}
	s.mu.Lock()
	dirty := s.dirty[scope] != 0
	s.mu.Unlock()
	if dirty {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ready, err := s.index.DenseServingReady(ctx, scope)
	return err == nil && ready
}

func (s *denseScheduler) stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.stopped = true
	s.cancel()
	s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
