//go:build integration

package knowl

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/store/postgres"
	"github.com/jackc/pgx/v5"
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

func TestPostgresLegacyIncident(t *testing.T) {
	dsn := os.Getenv("KNOWL_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	for _, mode := range []string{"ordinary", "protect", "handoff"} {
		t.Run(mode, func(t *testing.T) {
			parsed, err := url.Parse(dsn)
			if err != nil {
				t.Fatal(err)
			}
			schema := fmt.Sprintf("incident_%d", time.Now().UnixNano())
			identifier := pgx.Identifier{schema}.Sanitize()
			if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+identifier); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
					t.Error(err)
				}
			})
			query := parsed.Query()
			query.Set("search_path", schema)
			parsed.RawQuery = query.Encode()
			open := func() (incidentStore, error) { return postgres.Open(t.Context(), parsed.String()) }
			store, err := open()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			runIncident(t, mode, store, "", open)
		})
	}
}
