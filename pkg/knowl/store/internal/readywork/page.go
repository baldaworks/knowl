// Package readywork scans eligible operations in stable database order.
package readywork

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type Row interface{ Scan(dest ...any) error }
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}
type Scan func(Row, ...any) (knowl.ExecutionDescriptor, knowl.OperationKey, error)

// Select advances over unavailable descriptors without changing their queue state.
// The final four result columns form a unique ascending cursor. The ready-time
// column retains its native representation (Julian day or PostgreSQL timestamp).
func Select(ctx context.Context, db Queryer, query string, args []any, limit int, scan Scan) ([]knowl.ExecutionDescriptor, error) {
	var ready []knowl.ExecutionDescriptor
	rank, retirement := -2, 0 // Stored priority is 0 or 1; its negation sorts high first.
	var due any
	var id knowl.OperationID
	pageSize := limit
	for {
		rows, err := db.QueryContext(ctx, query, append(args, rank, retirement, due, id, pageSize)...)
		if err != nil {
			return nil, fmt.Errorf("select ready operations: %w", err)
		}
		count := 0
		for rows.Next() {
			count++
			candidate, key, scanErr := scan(rows, &rank, &retirement, &due, &id)
			if scanErr == nil {
				scanErr = Validate(key.Scope, key, candidate)
			}
			if errors.Is(scanErr, app.ErrExecutionDescriptorUnavailable) {
				continue
			}
			if scanErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("read ready descriptor: %w", scanErr)
			}
			// Transfer publication is not installed yet. Preserve the reservation without consuming retries.
			if candidate.RetirementPage != nil && candidate.RetirementPage.Transfer != nil {
				continue
			}
			ready = append(ready, candidate)
			if len(ready) == limit {
				break
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(ready) == limit || count < pageSize {
			return ready, nil
		}
		pageSize = 100
	}
}

// Validate checks a durable candidate against its scope and operation key.
func Validate(scope knowl.ScopeRef, key knowl.OperationKey, descriptor knowl.ExecutionDescriptor) error {
	if descriptor.Kind == knowl.WorkHierarchy || descriptor.Kind == knowl.WorkSourceRetirementPage {
		return app.ValidateGenericExecutionDescriptor(scope, descriptor)
	}
	return app.ValidateExecutionDescriptor(key, descriptor)
}
