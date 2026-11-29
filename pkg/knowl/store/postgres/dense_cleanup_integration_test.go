//go:build integration

package postgres

import (
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/storetest"
)

func TestDenseCleanup(t *testing.T) {
	s := nativeOpen(t, nativeOracleContainer(t), nativeOptions())
	storetest.RunDenseCleanup(t, s.db, "[1,0]")
}
