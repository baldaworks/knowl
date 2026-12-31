package provider

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/baldaworks/runtime/v2/agentconfig"
	acp "github.com/coder/acp-go-sdk"
	"github.com/metalagman/go-adk-acpagent/v2"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
)

type sessionCleaner interface {
	CheckSessionDeletion(ctx context.Context) error
	CleanupSession(ctx context.Context, id acp.SessionId, deleteHistory bool) error
}

// The agent process belongs to the worker. ADK state and all remote IDs opened
// during a correction loop belong only to this operation.
type operationSession struct {
	runner   *runner.Runner
	sessions session.Service
	id       string
	cleaner  sessionCleaner
	mu       sync.Mutex
	ids      []acp.SessionId
}

func (m *RuntimeMaintainer) startOperation(ctx context.Context, rt *maintainerRuntime) (*operationSession, error) {
	sessions := m.newSession()
	if sessions == nil {
		return nil, permanentProviderFailure(reasonProviderSetup)
	}
	run, err := m.newRunner(rt.wrapped, sessions)
	if err != nil {
		return nil, permanentProviderFailure(reasonProviderSetup)
	}
	req := &session.CreateRequest{AppName: maintainerAppName, UserID: maintainerUserID}
	if factory, ok := m.factory.(interface {
		GetAgentConfig(id string) (agentconfig.Config, error)
	}); ok {
		cfg, configErr := factory.GetAgentConfig(m.providerID)
		if configErr != nil {
			return nil, permanentProviderFailure(reasonProviderSetup)
		}
		if cfg.Type == agentconfig.AgentTypeCodexACP {
			req.State = map[string]any{acpagent.SessionStateKey: map[string]any{"meta": map[string]any{"codex": map[string]any{"ephemeral": true}}}}
		}
	}
	created, err := sessions.Create(ctx, req)
	if err != nil {
		return nil, transientProviderFailure(reasonProviderSession)
	}
	cleaner, _ := rt.agent.(sessionCleaner)
	return &operationSession{runner: run, sessions: sessions, id: created.Session.ID(), cleaner: cleaner}, nil
}

func (op *operationSession) observe(ctx context.Context) context.Context {
	if op.cleaner == nil {
		return ctx
	}
	return acpagent.WithNewSessionObserver(ctx, func(id acp.SessionId) {
		op.mu.Lock()
		defer op.mu.Unlock()
		if id != "" {
			op.ids = append(op.ids, id)
		}
	})
}

func (op *operationSession) finish() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := op.sessions.Delete(ctx, &session.DeleteRequest{AppName: maintainerAppName, UserID: maintainerUserID, SessionID: op.id}); err != nil {
		slog.Warn("maintenance session cleanup failed", "scope", "local")
	}
	op.mu.Lock()
	ids := op.ids
	op.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	deleteHistory := op.cleaner.CheckSessionDeletion(ctx) == nil
	for _, id := range ids {
		if err := op.cleaner.CleanupSession(ctx, id, deleteHistory); err != nil {
			slog.Warn("maintenance session cleanup failed", "scope", "remote", "delete_history", deleteHistory)
		}
	}
}
