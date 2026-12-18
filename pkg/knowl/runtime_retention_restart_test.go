package knowl

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/provider"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestRetentionStartupAfterInterruptedUpgrade(t *testing.T) {
	ctx := t.Context()
	config := DefaultConfig()
	config.Workspace = t.TempDir()
	config.StorePath = filepath.Join(config.Workspace, "history.sqlite")
	for _, direction := range []domain.MigrationDirection{domain.MigrationUp, domain.MigrationDown} {
		if _, err := sqlite.Migrate(ctx, config.StorePath, direction); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", config.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, q := range []string{
		`INSERT INTO knowl_sources(scope,source_id,source_type,config_digest,created_at,updated_at) VALUES ('inactive','archive','git','cfg',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO knowl_sync_runs(run_id,scope,source_id,config_digest,status,started_at,updated_at,unchanged,failure_class) VALUES ('history','inactive','archive','cfg','failed',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,5,'scan_invalid')`,
		`WITH RECURSIVE docs(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM docs WHERE n<4097)
 INSERT INTO knowl_sync_seen SELECT 'history','doc-'||n,'rev','path','{}',n FROM docs`,
	} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s, err := sqlite.Open(ctx, config.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.PruneSyncBatch(ctx, "inactive", 1024)
	if err != nil || r.Removed != 1024 || !r.More {
		t.Fatalf("partial batch: %v %v", r, err)
	}
	var busy, frames, copied int
	if err = db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied); err != nil || busy != 0 || frames < 1 || copied != frames {
		t.Fatalf("WAL %d %d %d: %v", busy, frames, copied, err)
	}
	t.Logf("first batch WAL frames %d", frames)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	host, err := NewHost(ctx, config, provider.Fixture{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var count int
		if err = db.QueryRowContext(ctx, `SELECT count(*) FROM knowl_sync_runs WHERE run_id='history' AND staging_state=2 AND status='failed' AND unchanged=5 AND failure_class='scan_invalid' AND NOT EXISTS(SELECT 1 FROM knowl_sync_seen WHERE run_id='history')`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("inactive backlog stalled or summary changed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
