package postgres

import (
	"context"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/legacyowner"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func (store *Store) LegacySourceDocument(ctx context.Context, source knowl.AcceptedSource) (knowl.SourceDocument, error) {
	return legacyowner.Lookup(ctx, store.db, source)
}
