package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	"strings"
	"testing"
	"time"
)

const retentionLegacyScope = "legacy"
const retentionPeerScope = "peer"

// LegacySync inserts a pre-retention run and returns its post-upgrade check.
func LegacySync(t *testing.T, db *sql.DB) func() {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO knowl_sources(scope,source_id,source_type,config_digest,created_at,updated_at) VALUES ('legacy','wiki','git','config',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO knowl_sync_runs(run_id,scope,source_id,config_digest,status,started_at,updated_at) VALUES ('old','legacy','wiki','config','succeeded',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO knowl_sync_seen VALUES ('old','doc','revision','path','{}',1)`,
		`INSERT INTO knowl_sync_candidates(run_id,document_id,action,last_seen_run_id,revision,accepted_source,candidate_digest) VALUES ('old','doc','active','old','rev','{}','digest')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM knowl_sync_runs JOIN knowl_sync_seen USING(run_id) JOIN knowl_sync_candidates USING(run_id,document_id) WHERE run_id='old' AND staging_state=0`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("legacy staging rows=%d: %v", n, err)
		}
	}
}

type retentionStore interface {
	app.SyncRetentionStore
	app.SourceStateStore
}

func CheckRetention(t *testing.T, db *sql.DB, s retentionStore) {
	t.Helper()
	ctx := t.Context()
	LegacySync(t, db)()
	timestamp := "2026-01-01T00:00:00Z"
	digest := strings.Repeat("a", 64)
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE knowl_sync_runs SET started_at='` + timestamp + `',updated_at='` + timestamp + `',config_digest='` + digest + `', maintenance_ready=TRUE,candidate_digest='` + digest + `',content_generation='gen'`)
	exec(`INSERT INTO knowl_source_lifecycle(scope,source_id,adapter,state,config_digest,authority_generation,activated_generation,activated_at,updated_at)
 VALUES ('legacy','wiki','git','active','` + digest + `','` + digest + `','` + digest + `',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	prune := func(want int64, more bool) {
		t.Helper()
		result, err := s.PruneSyncBatch(ctx, retentionLegacyScope, 1)
		if err != nil || result.Removed != want || result.More != more {
			t.Fatalf("prune %v %v", result, err)
		}
	}
	prune(0, false)
	if _, err := s.PreparedSync(ctx, retentionLegacyScope, "old"); !errors.Is(err, app.ErrSyncConflict) {
		t.Fatalf("digest: %v", err)
	}
	exec("UPDATE knowl_source_lifecycle SET ready=TRUE")
	exec("UPDATE knowl_sources SET last_success_run_id='old'")
	prune(0, false)
	exec("UPDATE knowl_sources SET last_success_run_id=''")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.PruneSyncBatch(cancelled, retentionLegacyScope, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	prune(1, true)
	if _, err := s.ScanDocuments(ctx, retentionLegacyScope, "old", 1); !errors.Is(err, app.ErrSyncStateTransition) {
		t.Fatal(err)
	}
	if _, err := s.PreparedSync(ctx, "other", "old"); !errors.Is(err, app.ErrSyncRunNotFound) {
		t.Fatal(err)
	}
	if _, err := s.PreparedSync(ctx, retentionLegacyScope, "old"); !errors.Is(err, app.ErrSyncStateTransition) {
		t.Fatal(err)
	}
	exec("UPDATE knowl_source_lifecycle SET ready=FALSE")
	runs, err := s.ResumableSyncRuns(ctx, retentionLegacyScope, 1)
	if err != nil || len(runs) > 0 {
		t.Fatalf("resurrected: %v %v", runs, err)
	}
	prune(1, true)
	prune(0, true)
	prune(0, false)
	_, err = s.FinalizeSync(ctx, app.SyncFinalization{RunID: "old", Scope: retentionLegacyScope, SourceID: "wiki", Generation: "gen", CandidateDigest: digest, FinalizedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
}

// CheckRetentionGrowth exercises both dialects with identical historical data.
func CheckRetentionGrowth(t *testing.T, db *sql.DB, s retentionStore) {
	t.Helper()
	ctx := t.Context()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d want %d: %v", q, got, want, err)
		}
	}
	for _, scope := range []string{"archive", retentionPeerScope} {
		exec(`INSERT INTO knowl_sources(scope,source_id,source_type,config_digest,created_at,updated_at) VALUES ('` + scope + `','wiki','git','config',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	}
	for _, n := range []int{12, 24} {
		// Duplicate the immutable staging payloads for an unchanged corpus.
		for _, scope := range []string{"archive", retentionPeerScope} {
			if scope == retentionPeerScope && n == 24 {
				continue
			}
			for i := n / 2; i < n; i++ {
				id := fmt.Sprintf("%s-%d", scope, i)
				status := "succeeded"
				if i%2 == 0 {
					status = "failed"
				}
				exec(`INSERT INTO knowl_sync_runs(run_id,scope,source_id,config_digest,status,started_at,updated_at) VALUES ('` + id + `','` + scope + `','wiki','config','` + status + `',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
				exec(`INSERT INTO knowl_sync_seen VALUES ('` + id + `','doc','revision','path','{}',1)`)
				if status == "succeeded" {
					exec(`INSERT INTO knowl_sync_candidates(run_id,document_id,action,last_seen_run_id,revision,accepted_source,candidate_digest) VALUES ('` + id + `','doc','active','` + id + `','rev','{}','digest')`)
					exec(`UPDATE knowl_sources SET last_success_run_id='` + id + `', checkpoint='stable' WHERE scope='` + scope + `'`)
				}
			}
		}
		for step := 0; ; step++ {
			result, err := s.PruneSyncBatch(ctx, "archive", 7)
			if err != nil || result.Removed > 7 || step > 60 {
				t.Fatalf("batch %v: %v", result, err)
			}
			if !result.More {
				break
			}
		}
		for _, table := range []string{"knowl_sync_seen", "knowl_sync_candidates"} {
			count("SELECT count(*) FROM "+table+" WHERE run_id LIKE 'archive-%'", 1)
		}
		count("SELECT count(*) FROM knowl_sync_runs WHERE scope='archive'", n-6)
		count("SELECT count(*) FROM knowl_sync_runs WHERE scope='archive' AND status='failed'", (n-6)/2)
		count("SELECT count(*) FROM knowl_sync_seen WHERE run_id LIKE 'peer-%'", 6)
		count("SELECT count(*) FROM knowl_sources WHERE scope='archive' AND checkpoint='stable'", 1)
	}
}

// CheckRetentionBounds checks a run larger than a batch and multiple recoverable
// successes even when the caller requests only one for recovery.
func CheckRetentionBounds(t *testing.T, db *sql.DB, s retentionStore) {
	t.Helper()
	ctx := t.Context()
	for _, stmt := range []string{
		`INSERT INTO knowl_sync_runs(run_id,scope,source_id,config_digest,status,started_at,updated_at)
 VALUES ('large','legacy','wiki','config','failed',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`WITH RECURSIVE nums(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM nums WHERE n<2050)
 INSERT INTO knowl_sync_seen(run_id,document_id,revision,path,descriptor,ordinal) SELECT 'large','doc-'||n,'r','path','{}',n FROM nums`,
		`WITH RECURSIVE nums(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM nums WHERE n<101)
 INSERT INTO knowl_sync_runs(run_id,scope,source_id,config_digest,status,maintenance_ready,started_at,updated_at)
 SELECT 'retry-'||n,scope,source_id,config_digest,'succeeded',TRUE,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z' FROM nums CROSS JOIN knowl_source_lifecycle WHERE scope='legacy'`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []int64{1024, 1024, 2, 0} {
		r, err := s.PruneSyncBatch(ctx, retentionLegacyScope, 1024)
		if err != nil || r.Removed != want || r.More != (want > 0) {
			t.Fatalf("large run %v %v", r, err)
		}
	}
	runs, err := s.ResumableSyncRuns(ctx, retentionLegacyScope, 1000)
	if err != nil || len(runs) != 101 {
		t.Fatalf("protected %d: %v", len(runs), err)
	}
}
