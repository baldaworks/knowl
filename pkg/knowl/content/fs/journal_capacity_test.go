package fs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/okf"
)

func TestAppendBeyondSourceSizePreservesJournal(t *testing.T) {
	history := strings.Repeat("h", defaultMaxBytes-64)
	existing := []byte("# Log\n\n## 2026-11-30\n* " + history + "\n")
	after, err := appendLogEntry(existing, stageManifest{OperationID: "operation", LogDate: "2026-12-01"}, "generation", defaultMaxJournalBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) <= defaultMaxBytes {
		t.Fatal("fixture did not cross source size limit")
	}
	log, err := okf.ValidateLog("log.md", after, journalLimits(defaultMaxJournalBytes))
	if err != nil {
		t.Fatal(err)
	}
	if len(log.Groups) != 2 || len(log.Groups[1].Entries) != 1 || log.Groups[1].Entries[0] != history {
		t.Fatal("previous journal history changed")
	}
}

func TestConfiguredJournalLimit(t *testing.T) {
	root := t.TempDir()
	w, err := New(root, WithMaxJournalBytes(1024))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, canonicalLogPath)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	small, err := New(root, WithMaxJournalBytes(len(before)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appendLogEntry(before, stageManifest{OperationID: "test", LogDate: "2026-12-03"}, "gen", small.maxJournalBytes); err == nil {
		t.Fatal("append exceeded configured limit")
	}
	smaller, err := New(root, WithMaxJournalBytes(len(before)-1))
	if err != nil {
		t.Fatal(err)
	}
	if err := smaller.Validate(); err == nil {
		t.Fatal("validation accepted oversized journal")
	}
	after, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("journal changed: %v", err)
	}
}
