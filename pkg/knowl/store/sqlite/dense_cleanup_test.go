package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/storetest"
)

func TestDenseCleanup(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "gc.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	storetest.RunDenseCleanup(t, s.db, []byte{0, 0, 128, 63, 0, 0, 0, 0})
}
