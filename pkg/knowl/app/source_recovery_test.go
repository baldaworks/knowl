package app_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestRecoveryUsesFullSourceOperationID(t *testing.T) {
	doc := knowl.DocumentID("wiki/" + strings.Repeat("я", 110))
	source := retirementAccepted("wiki-filesystem", "legacy", doc, "v1", "text/markdown")
	source.SourceDocument.URI = "https://example.invalid/wiki/page"
	id, err := app.SourceOperationID(knowl.OperationKey{Scope: source.Scope, Source: source.Source, Version: source.Version})
	if err != nil || len(id) <= 256 {
		t.Fatalf("generate long source operation ID: bytes=%d err=%v", len(id), err)
	}
	read := app.OrphanSourceOperationReadRequest{Scope: source.Scope, After: id, Limit: 1}
	if err := app.ValidateOrphanSourceOperationRead(read); err != nil {
		t.Errorf("resume after long ID: %v", err)
	}
	req := app.SourceLifecycleRecoveryRequest{
		Scope: source.Scope, Owner: retirementOwner(source), Source: source, OperationID: id,
		AuthorityGeneration: strings.Repeat("a", 64), AuthorityEpoch: 1,
		PageID: "page", PageDigest: strings.Repeat("b", 64), RecoveredAt: time.Now().UTC(),
	}
	payload, digest, err := app.EncodeSourceLifecycleRecoveryProof(req)
	if err != nil {
		t.Fatalf("encode proof: %v", err)
	}
	state := knowl.SourceLifecycle{Scope: req.Scope, Owner: req.Owner, ActivatedAt: req.RecoveredAt, RecoveryProofDigest: digest}
	if err := app.ValidateSourceLifecycleRecoveryPayload(state, payload); err != nil {
		t.Fatalf("read proof: %v", err)
	}
	req.OperationID = knowl.OperationID(strings.Repeat("a", app.MaxSourceLifecycleRecoveryProofBytes))
	if _, _, err := app.EncodeSourceLifecycleRecoveryProof(req); !errors.Is(err, app.ErrSourceLifecycleInvalid) {
		t.Errorf("oversized proof: %v", err)
	}
}
