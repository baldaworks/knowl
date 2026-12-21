//go:build integration

package knowl

import (
	"os"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/store/postgres"
)

func TestPostgresTransferPublication(t *testing.T) {
	dsn := os.Getenv("KNOWL_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	store, err := postgres.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runIncident(t, incidentPublishMode, store, "", func() (incidentStore, error) { return postgres.Open(t.Context(), dsn) })
}
