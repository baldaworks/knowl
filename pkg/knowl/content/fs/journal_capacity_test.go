package fs

import (
	"strings"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/okf"
)

func TestAppendBeyondSourceSizePreservesJournal(t *testing.T) {
	history := strings.Repeat("h", defaultMaxBytes-64)
	existing := []byte("# Log\n\n## 2026-11-30\n* " + history + "\n")
	after, err := appendLogEntry(existing, stageManifest{OperationID: "operation", LogDate: "2026-12-01"}, "generation")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) <= defaultMaxBytes {
		t.Fatal("fixture did not cross source size limit")
	}
	log, err := okf.ValidateLog("log.md", after, okfLimits(maxJournalBytes))
	if err != nil {
		t.Fatal(err)
	}
	if len(log.Groups) != 2 || len(log.Groups[1].Entries) != 1 || log.Groups[1].Entries[0] != history {
		t.Fatal("previous journal history changed")
	}
}
