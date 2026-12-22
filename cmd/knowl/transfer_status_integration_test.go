//go:build integration

package main

import (
	"os"
	"testing"
)

func TestPostgresTransferStatusCommands(t *testing.T) {
	dsn := os.Getenv("KNOWL_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	testTransferStatusCommands(t, dsn)
}
