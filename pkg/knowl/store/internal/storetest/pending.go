package storetest

import (
	"database/sql"
	"testing"
)

// PendingBinding checks that a 00035 pending declaration survives upgrade unchanged.
func PendingBinding(t *testing.T, db *sql.DB, upgrade func()) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO knowl_source_supersession VALUES ('test','git','old','git','new','pending',7,NULL)`); err != nil {
		t.Fatal(err)
	}
	upgrade()
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM knowl_source_supersession WHERE scope='test' AND predecessor_adapter='git' AND predecessor_id='old' AND successor_adapter='git' AND successor_id='new' AND phase='pending' AND generation=7 AND accepted_run_id IS NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending binding count=%d err=%v", count, err)
	}
}
