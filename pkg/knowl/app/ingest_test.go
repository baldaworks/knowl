package app_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	contentfs "github.com/baldaworks/knowl/pkg/knowl/content/fs"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	"github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

func TestDefaultReadLimitsAllowLargeWikiDocuments(t *testing.T) {
	const reportedLargeDocumentCharacters = 108_416

	limits := app.DefaultReadLimits()
	if limits.Characters != 256<<10 {
		t.Fatalf("default character limit = %d, want %d", limits.Characters, 256<<10)
	}
	if limits.Characters <= reportedLargeDocumentCharacters {
		t.Fatalf("default character limit = %d, must exceed reported document size %d", limits.Characters, reportedLargeDocumentCharacters)
	}
}

func TestProviderFreeIngestFailsBeforeDurableMutation(t *testing.T) {
	ctx := context.Background()
	workspace, store, _, _ := newWorkflow(t, false, nil)
	service, err := app.NewIngestService(workspace, store, store, nil, app.IngestOptions{})
	if err != nil {
		t.Fatalf("new provider-free ingest service: %v", err)
	}
	envelope := sourceEnvelope([]byte("secret provider-free source"))

	tests := []struct {
		name string
		call func() error
	}{
		{name: "submit", call: func() error { _, callErr := service.Submit(ctx, envelope); return callErr }},
		{name: "execute", call: func() error { _, callErr := service.Execute(ctx, app.IngestSubmission{}); return callErr }},
		{name: "run to terminal", call: func() error { _, callErr := service.RunToTerminal(ctx, knowl.WorkClaim{}); return callErr }},
		{name: "ingest", call: func() error { _, callErr := service.Ingest(ctx, envelope); return callErr }},
		{name: "preview", call: func() error { _, callErr := service.Preview(ctx, envelope); return callErr }},
		{name: "file plan", call: func() error { _, callErr := service.FilePlan(ctx, envelope, knowl.ModelEditPlan{}); return callErr }},
		{name: "apply", call: func() error { _, callErr := service.Apply(ctx, envelope.Scope, "operation"); return callErr }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if callErr := test.call(); !errors.Is(callErr, app.ErrMaintainerUnavailable) {
				t.Fatalf("error = %v, want maintainer unavailable", callErr)
			}
		})
	}

	inspection, err := workspace.Inspect(ctx, envelope.Scope)
	if err != nil {
		t.Fatalf("inspect provider-free workspace: %v", err)
	}
	if len(inspection.RawSources) != 0 {
		t.Fatalf("provider-free ingest accepted raw sources: %#v", inspection.RawSources)
	}
	ready, err := store.ResumeReady(ctx, envelope.Scope, 10)
	if err != nil {
		t.Fatalf("read provider-free operations: %v", err)
	}
	if len(ready) != 0 {
		t.Fatalf("provider-free ingest reserved operations: %#v", ready)
	}
	if _, err := service.Recover(ctx); err != nil {
		t.Fatalf("provider-free recovery: %v", err)
	}
}

func TestIngestInvalidSourceSignalsFailDurably(t *testing.T) {
	ctx := t.Context()
	workspace, store, service, maintainer := newWorkflow(t, false, nil)
	content := []byte{0xff}
	envelope := sourceEnvelope(content)
	result, err := service.Ingest(ctx, envelope)
	if !errors.Is(err, wiki.ErrSourceSignalsInvalid) {
		t.Fatalf("error=%v, want invalid source signals", err)
	}
	operation, err := store.Operation(ctx, envelope.Scope, result.Operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []knowl.Operation{result.Operation, operation} {
		if op.Status != knowl.StatusFailed || op.Failure == nil || op.Failure.Class != "source_signals" || op.Failure.Reason != "" {
			t.Fatalf("failed operation=%#v", op)
		}
	}
	if maintainer.calls() != 0 {
		t.Fatal("invalid source reached provider")
	}
	if _, err := workspace.LoadStage(ctx, envelope.Scope, operation.ID); !errors.Is(err, app.ErrStageNotFound) {
		t.Fatalf("stage error=%v, want absent", err)
	}
	inspection, err := workspace.Inspect(ctx, envelope.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspection.RawSources) != 1 {
		t.Fatalf("raw sources=%d", len(inspection.RawSources))
	}
	raw, err := workspace.ReadSource(ctx, inspection.RawSources[0].Source, app.DefaultReadLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, content) {
		t.Fatal("immutable raw changed")
	}
}

func TestIngestReviewApplyReplayAndProject(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, maintainer := newWorkflow(t, false, nil)
	content := []byte("source text")
	envelope := sourceEnvelope(content)

	planned, err := service.Ingest(ctx, envelope)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if planned.Operation.Status != knowl.StatusAwaitingReview {
		t.Fatalf("planned status = %q, want awaiting_review", planned.Operation.Status)
	}
	if planned.Commit != nil {
		t.Fatal("review-only ingest committed canonical content")
	}
	if _, err := os.Stat(filepath.Join(workspace.Root(), "wiki", "entities", "one.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("planned page stat = %v, want absent", err)
	}
	if maintainer.calls() != 1 {
		t.Fatalf("maintainer calls after initial ingest = %d, want 1", maintainer.calls())
	}
	if _, err := workspace.LoadStage(ctx, envelope.Scope, planned.Operation.ID); err != nil {
		t.Fatalf("load durable review stage: %v", err)
	}

	applied, err := service.Apply(ctx, envelope.Scope, planned.Operation.ID)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.Operation.Status != knowl.StatusCommitted {
		t.Fatalf("applied status = %q, want committed", applied.Operation.Status)
	}
	if applied.Commit == nil || len(applied.Commit.Files) != 4 {
		t.Fatalf("commit = %#v, want two pages, root catalog, and log", applied.Commit)
	}
	page, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "entities", "one.md"))
	if err != nil {
		t.Fatalf("read committed page: %v", err)
	}
	if string(page) != string(planPageContent) {
		t.Fatalf("committed page = %q", page)
	}
	logContent, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "log.md"))
	if err != nil {
		t.Fatalf("read commit log: %v", err)
	}
	if !contains(string(logContent), strings.ReplaceAll(string(planned.Operation.ID), "-", `\u002d`)) {
		t.Fatalf("commit log does not cite operation: %q", logContent)
	}
	results, err := store.Search(ctx, envelope.Scope, "One", knowl.ReadLimits{Pages: 5}, nil)
	if err != nil {
		t.Fatalf("search projected page: %v", err)
	}
	if len(results) != 1 || results[0].ID != testPageID {
		t.Fatalf("search results = %#v", results)
	}
	if len(results[0].SourceRefs) != 1 || results[0].SourceRefs[0] != testSourceRef {
		t.Fatalf("search source refs = %#v", results[0].SourceRefs)
	}
	links, err := store.Links(ctx, envelope.Scope, testPageID, knowl.ReadLimits{Pages: 5})
	if err != nil {
		t.Fatalf("read projected links: %v", err)
	}
	if len(links) != 1 || links[0].To != "entities/two" {
		t.Fatalf("projected links = %#v", links)
	}

	replay, err := service.Ingest(ctx, envelope)
	if err != nil {
		t.Fatalf("replay ingest: %v", err)
	}
	if replay.Operation.Status != knowl.StatusCommitted {
		t.Fatalf("replay status = %q, want committed", replay.Operation.Status)
	}
	if maintainer.calls() != 1 {
		t.Fatalf("maintainer calls after replay = %d, want 1", maintainer.calls())
	}
	secondLog, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "log.md"))
	if err != nil {
		t.Fatalf("read replay log: %v", err)
	}
	if string(secondLog) != string(logContent) {
		t.Fatal("replay changed the canonical log")
	}
}

func TestSubmitPolicyChangeCreatesNewDurableExecutionDescriptor(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, maintainer := newWorkflow(t, false, nil, func(schema knowl.SchemaDocument) knowl.ModelEditPlan {
		return knowl.ModelEditPlan{
			SchemaDigest: schema.Digest,
			SourceRefs:   []string{testSourceRef},
			Edits:        []knowl.FileEdit{},
			Rationale:    "verify durable schema snapshot",
		}
	})
	envelope := sourceEnvelope([]byte("durable source"))
	first, err := service.Submit(ctx, envelope)
	if err != nil {
		t.Fatalf("first submit: %v", err)
	}
	descriptor, err := store.Execution(ctx, envelope.Scope, first.Operation.ID)
	if err != nil {
		t.Fatalf("read execution descriptor: %v", err)
	}
	if descriptor.Source.Source != envelope.Source || descriptor.Source.Version != envelope.Version {
		t.Fatalf("stored source = %#v, want envelope identity", descriptor.Source)
	}

	schemaPath := filepath.Join(workspace.Root(), "schema.md")
	currentSchema, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema fixture: %v", err)
	}
	if err := os.WriteFile(schemaPath, append(currentSchema, []byte("\nReplay policy change.\n")...), 0o600); err != nil {
		t.Fatalf("change schema fixture: %v", err)
	}
	replay, err := service.Submit(ctx, envelope)
	if err != nil {
		t.Fatalf("replay submit: %v", err)
	}
	if !replay.NeedsExecution() || replay.Operation.ID == first.Operation.ID {
		t.Fatalf("policy-changed submission = %#v, want distinct new work", replay.Operation)
	}
	if _, err := service.Execute(ctx, replay); err != nil {
		t.Fatalf("execute policy-changed submission: %v", err)
	}
	if got := maintainer.schemaDigest(); got == descriptor.Schema.Digest {
		t.Fatalf("maintainer schema digest = %q, want current policy digest", got)
	}
}

func TestIngestAcceptsAndCommitsNoOpPlan(t *testing.T) {
	ctx := context.Background()
	workspace, _, service, _ := newWorkflow(t, false, nil, func(schema knowl.SchemaDocument) knowl.ModelEditPlan {
		return knowl.ModelEditPlan{
			SchemaDigest: schema.Digest,
			SourceRefs:   []string{testSourceRef},
			Edits:        []knowl.FileEdit{},
			Rationale:    "source requires no canonical changes",
		}
	})
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("ingest no-op plan: %v", err)
	}
	if planned.Operation.Status != knowl.StatusAwaitingReview || len(planned.Plan.Edits) != 0 {
		t.Fatalf("planned no-op = %#v", planned)
	}
	applied, err := service.Apply(ctx, "local", planned.Operation.ID)
	if err != nil {
		t.Fatalf("apply no-op plan: %v", err)
	}
	if applied.Operation.Status != knowl.StatusCommitted || applied.Commit == nil {
		t.Fatalf("applied no-op = %#v", applied)
	}
	if len(applied.Commit.Files) != 1 || applied.Commit.Files[0] != "wiki/log.md" {
		t.Fatalf("no-op commit files = %#v, want provenance log", applied.Commit.Files)
	}
	logContent, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "log.md"))
	if err != nil {
		t.Fatalf("read no-op commit log: %v", err)
	}
	if !contains(string(logContent), strings.ReplaceAll(string(planned.Operation.ID), "-", `\u002d`)) {
		t.Fatalf("no-op commit log does not cite operation: %q", logContent)
	}
}

func TestIngestCommitsIndexAlongsidePagesAndLog(t *testing.T) {
	ctx := context.Background()
	workspace, _, service, maintainer := newWorkflow(t, false, nil)
	indexPath := filepath.Join(workspace.Root(), "wiki", "index.md")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	maintainer.mu.Lock()
	maintainer.plan.Edits = []knowl.FileEdit{
		{Path: testPagePath, Content: planPageContent},
		{Path: testPageTwoPath, Content: planSupportingContent},
	}
	maintainer.plan.CatalogAdditions = []knowl.CatalogAddition{{Path: testRootCatalogPath, ExpectedDigest: digest(indexBefore), Children: []string{testPagePath, testPageTwoPath}}}
	maintainer.mu.Unlock()
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	result, err := service.Apply(ctx, "local", planned.Operation.ID)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if result.Operation.Status != knowl.StatusCommitted || len(result.Commit.Files) != 4 {
		t.Fatalf("index commit result = %#v, want two pages, index, and log", result)
	}
	indexAfter, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read updated index: %v", err)
	}
	if !strings.HasPrefix(string(indexAfter), string(indexBefore)) {
		t.Fatal("original index rewritten")
	}
	destinations, malformed := wiki.IndexDestinations(string(indexAfter), 3)
	if malformed || len(destinations) != 2 {
		t.Fatalf("updated index links=%v malformed=%v", destinations, malformed)
	}
	for _, expected := range []string{testPagePath, testPageTwoPath} {
		found := false
		for _, destination := range destinations {
			target, external, valid := wiki.ResolveIndexDestination("index.md", destination)
			found = found || (valid && !external && "wiki/"+target == expected)
		}
		if !found {
			t.Fatalf("missing index target %s", expected)
		}
	}
}

func TestConcurrentReviewReplayConvergesToOneOperation(t *testing.T) {
	ctx := context.Background()
	_, store, service, maintainer := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("source text"))
	type outcome struct {
		result app.IngestResult
		err    error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			result, ingestErr := service.Ingest(ctx, envelope)
			results <- outcome{result: result, err: ingestErr}
		}()
	}
	var operationID knowl.OperationID
	for range 2 {
		outcome := <-results
		if outcome.err != nil {
			t.Fatalf("concurrent ingest: %v", outcome.err)
		}
		if operationID == "" {
			operationID = outcome.result.Operation.ID
		} else if outcome.result.Operation.ID != operationID {
			t.Fatalf("concurrent operation IDs = %q and %q", operationID, outcome.result.Operation.ID)
		}
	}
	operation, err := store.Operation(ctx, "local", operationID)
	if err != nil {
		t.Fatalf("read converged operation: %v", err)
	}
	if operation.Status != knowl.StatusAwaitingReview {
		t.Fatalf("converged operation status = %q", operation.Status)
	}
	if maintainer.calls() < 1 {
		t.Fatal("concurrent ingest never invoked maintainer")
	}
}

func TestIngestRejectsStaleReviewedPlan(t *testing.T) {
	ctx := context.Background()
	before := []byte("---\nid: entities/stale\ntitle: Stale\ntype: entity\ndescription: Stale fixture page.\ntags: [stale]\nsource_refs:\n  - " + testSourceRef + "\n---\n# Stale\n\nbefore\n")
	workspace, store, service, _ := newWorkflow(t, false, nil, func(schema knowl.SchemaDocument) knowl.ModelEditPlan {
		return knowl.ModelEditPlan{
			SchemaDigest: schema.Digest,
			SourceRefs:   []string{testSourceRef},
			Edits:        []knowl.FileEdit{{Path: "wiki/entities/stale.md", ExpectedDigest: digest(before), Content: []byte("---\nid: entities/stale\ntitle: Stale\ntype: entity\ndescription: Stale fixture page.\ntags: [stale]\nsource_refs:\n  - " + testSourceRef + "\n---\n# Stale\n\nafter\n")}},
		}
	})
	if err := os.WriteFile(filepath.Join(workspace.Root(), "wiki", "entities", "stale.md"), before, 0o600); err != nil {
		t.Fatalf("write stale fixture: %v", err)
	}
	// Project the real existing fixtures so their complete snapshots are selected.
	if _, err := workspace.AcceptSource(ctx, sourceEnvelope([]byte("source text"))); err != nil {
		t.Fatal(err)
	}
	fixtureSnapshot, err := workspace.Snapshot(ctx, testSourceScope)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rebuild(ctx, fixtureSnapshot); err != nil {
		t.Fatal(err)
	}
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("ingest stale plan: %v", err)
	}
	humanEdit := []byte("---\nid: entities/stale\ntitle: Human edit\ntype: entity\ndescription: Concurrent human edit.\ntags: [human-edit]\nsource_refs:\n  - " + testSourceRef + "\n---\n# Human edit\n")
	if err := os.WriteFile(filepath.Join(workspace.Root(), "wiki", "entities", "stale.md"), humanEdit, 0o600); err != nil {
		t.Fatalf("write human edit: %v", err)
	}
	_, err = service.Apply(ctx, "local", planned.Operation.ID)
	if !errors.Is(err, contentfs.ErrPrecondition) {
		t.Fatalf("stale apply error = %v, want precondition", err)
	}
	operation, err := store.Operation(ctx, "local", planned.Operation.ID)
	if err != nil {
		t.Fatalf("read failed operation: %v", err)
	}
	if operation.Status != knowl.StatusFailed {
		t.Fatalf("stale operation status = %q, want failed", operation.Status)
	}
	content, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "entities", "stale.md"))
	if err != nil {
		t.Fatalf("read human edit: %v", err)
	}
	if string(content) != string(humanEdit) {
		t.Fatalf("human edit was overwritten: %q", content)
	}
	logBaseline(t, struct {
		CaseID    string `json:"case_id"`
		Preserved bool   `json:"canonical_preserved"`
		Outcome   string `json:"outcome"`
	}{"stale-write", true, baselineMet})
}

func TestIngestRejectsStaleSchemaAtApply(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, _ := newWorkflow(t, false, nil)
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	schemaPath := filepath.Join(workspace.Root(), "schema.md")
	schema, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	if err := os.WriteFile(schemaPath, append(schema, []byte("\noperator change\n")...), 0o600); err != nil {
		t.Fatalf("change schema: %v", err)
	}
	_, err = service.Apply(ctx, "local", planned.Operation.ID)
	if !errors.Is(err, contentfs.ErrPrecondition) {
		t.Fatalf("stale schema error = %v, want precondition", err)
	}
	operation, err := store.Operation(ctx, "local", planned.Operation.ID)
	if err != nil {
		t.Fatalf("read stale schema operation: %v", err)
	}
	if operation.Status != knowl.StatusFailed {
		t.Fatalf("stale schema status = %q, want failed", operation.Status)
	}
}

func TestProjectionFailureLeavesCanonicalCommitRetryable(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, _ := newWorkflow(t, false, failingIndex{})
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	result, err := service.Apply(ctx, "local", planned.Operation.ID)
	if !errors.Is(err, app.ErrProjection) {
		t.Fatalf("projection error = %v, want projection error", err)
	}
	operation, err := store.Operation(ctx, "local", planned.Operation.ID)
	if err != nil {
		t.Fatalf("read committed operation: %v", err)
	}
	if operation.Status != knowl.StatusApplying || operation.Failure != nil {
		t.Fatalf("projection failure operation = %#v, want retryable applying", operation)
	}
	if result.Commit == nil {
		t.Fatal("projection failure did not report the canonical commit")
	}
	if _, err := os.Stat(filepath.Join(workspace.Root(), "wiki", "entities", "one.md")); err != nil {
		t.Fatalf("canonical page missing after projection failure: %v", err)
	}
}

func TestRunToTerminalPlansAndCommitsClaimedOperation(t *testing.T) {
	ctx := context.Background()
	_, store, service, maintainer := newWorkflow(t, false, nil)
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("runner source")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	claim := claimReady(t, store, submission.Operation.Key.Scope)

	result, err := service.RunToTerminal(ctx, claim)
	if err != nil {
		t.Fatalf("run to terminal: %v", err)
	}
	if result.Operation.Status != knowl.StatusCommitted || result.Commit == nil {
		t.Fatalf("runner result = %#v, want committed", result)
	}
	if maintainer.calls() != 1 {
		t.Fatalf("maintainer calls = %d, want 1", maintainer.calls())
	}
}

func TestRunToTerminalAdoptsDurableStageWithoutReplanning(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, maintainer := newWorkflow(t, false, nil)
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("staged source")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	schema, err := workspace.Schema(ctx, submission.Operation.Key.Scope)
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	inspection, err := workspace.Inspect(ctx, submission.Operation.Key.Scope)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	staged, err := workspace.StagePlan(ctx, knowl.ValidatedEditPlan{
		OperationID:  string(submission.Operation.ID),
		Scope:        submission.Operation.Key.Scope,
		SchemaDigest: schema.Digest,
		SourceRefs:   []string{testSourceRef},
		Edits: []knowl.FileEdit{
			{Path: testPagePath, Content: planPageContent},
			{Path: testPageTwoPath, Content: planSupportingContent},
			{Path: testRootCatalogPath, ExpectedDigest: inspection.Index.Digest, Content: []byte(inspection.Index.Content + "\n* [One](entities/one.md)\n* [Two](entities/two.md)\n")},
		},
	})
	if err != nil {
		t.Fatalf("stage plan: %v", err)
	}
	restartedWorkspace, err := contentfs.New(workspace.Root())
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	restartedService, err := app.NewIngestService(restartedWorkspace, store, store, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatalf("recreate ingest service: %v", err)
	}
	result, err := restartedService.RunToTerminal(ctx, claimReady(t, store, submission.Operation.Key.Scope))
	if err != nil {
		t.Fatalf("run staged operation: %v", err)
	}
	if result.Operation.Status != knowl.StatusCommitted || result.Staged.Digest != staged.Digest {
		t.Fatalf("runner result = %#v, want adopted stage %q", result, staged.Digest)
	}
	if maintainer.calls() != 0 {
		t.Fatalf("maintainer calls = %d, want no replanning", maintainer.calls())
	}
}

func TestRunToTerminalFailsPlannedOperationWithoutStage(t *testing.T) {
	ctx := context.Background()
	_, store, service, maintainer := newWorkflow(t, false, nil)
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("missing stage")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := store.SavePlan(ctx, submission.Operation.ID, knowl.PlanSummary{
		OperationID: string(submission.Operation.ID), Digest: "missing-stage", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("save plan state: %v", err)
	}
	result, err := service.RunToTerminal(ctx, claimReady(t, store, submission.Operation.Key.Scope))
	if !errors.Is(err, app.ErrStageNotFound) {
		t.Fatalf("run without stage error = %v, want stage not found", err)
	}
	if result.Operation.Status != knowl.StatusFailed || result.Operation.Failure == nil || result.Operation.Failure.Class != "staging" {
		t.Fatalf("runner result = %#v, want failed staging", result)
	}
	if maintainer.calls() != 0 {
		t.Fatalf("maintainer calls = %d, want 0", maintainer.calls())
	}
}

func TestRunToTerminalPreservesTransientClassifiedFailure(t *testing.T) {
	tests := []struct {
		name       string
		retryable  bool
		wantStatus knowl.OperationStatus
	}{
		{name: "transient", retryable: true, wantStatus: knowl.StatusReceived},
		{name: "permanent", retryable: false, wantStatus: knowl.StatusFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			workspace, store, _, _ := newWorkflow(t, false, nil)
			service, err := app.NewIngestService(workspace, store, store, classifiedFailureMaintainer{
				err: classifiedTestError{class: testProviderFailureClass, reason: "provider_run", retryable: test.retryable},
			}, app.IngestOptions{AutoApply: true})
			if err != nil {
				t.Fatalf("new ingest service: %v", err)
			}
			submission, err := service.Submit(ctx, sourceEnvelope([]byte("classified provider failure")))
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			result, runErr := service.RunToTerminal(ctx, claimReady(t, store, submission.Operation.Key.Scope))
			if runErr == nil {
				t.Fatal("RunToTerminal() error = nil")
			}
			operation, err := store.Operation(ctx, submission.Operation.Key.Scope, submission.Operation.ID)
			if err != nil {
				t.Fatalf("read operation: %v", err)
			}
			if operation.Status != test.wantStatus {
				t.Fatalf("operation status = %q, want %q", operation.Status, test.wantStatus)
			}
			if test.retryable {
				if operation.Failure != nil || result.Operation.Status == knowl.StatusFailed {
					t.Fatalf("transient result = %#v, operation = %#v", result, operation)
				}
			} else if operation.Failure == nil || operation.Failure.Class != testProviderFailureClass || operation.Failure.Reason != "provider_run" || result.Operation.Status != knowl.StatusFailed {
				t.Fatalf("permanent result = %#v, operation = %#v", result, operation)
			}
		})
	}
}

func TestRunToTerminalRetriesAfterCanonicalProjectionFailure(t *testing.T) {
	ctx := context.Background()
	index := &failOnceProjectionIndex{}
	workspace, store, _, maintainer := newWorkflowWithOptions(t, app.IngestOptions{}, index)
	operations := expiredApplyLeaseOperations{OperationStore: store}
	service, err := app.NewIngestService(workspace, operations, index, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("retry projection")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	claim := claimReady(t, store, submission.Operation.Key.Scope)
	first, err := service.RunToTerminal(ctx, claim)
	if !errors.Is(err, app.ErrProjection) {
		t.Fatalf("first run error = %v, want projection failure", err)
	}
	if first.Operation.Status != knowl.StatusApplying || first.Commit == nil {
		t.Fatalf("first result = %#v, want retryable canonical commit", first)
	}
	logBeforeRetry, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "log.md"))
	if err != nil {
		t.Fatalf("read log before retry: %v", err)
	}
	restartedWorkspace, err := contentfs.New(workspace.Root())
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	restartedService, err := app.NewIngestService(restartedWorkspace, operations, index, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatalf("recreate ingest service: %v", err)
	}
	second, err := restartedService.RunToTerminal(ctx, claim)
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if second.Operation.Status != knowl.StatusCommitted || second.Commit == nil || second.Commit.Generation != first.Commit.Generation {
		t.Fatalf("retry result = %#v, want same committed generation", second)
	}
	logAfterRetry, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "log.md"))
	if err != nil {
		t.Fatalf("read log after retry: %v", err)
	}
	if string(logAfterRetry) != string(logBeforeRetry) {
		t.Fatal("retry duplicated the canonical provenance log entry")
	}
	if maintainer.calls() != 1 {
		t.Fatalf("maintainer calls = %d, want stage reuse", maintainer.calls())
	}
}

func TestRunToTerminalRetriesAfterCommitOutcomeFailure(t *testing.T) {
	ctx := context.Background()
	workspace, store, _, maintainer := newWorkflow(t, false, nil)
	operations := &failOnceOutcomeStore{OperationStore: store}
	service, err := app.NewIngestService(workspace, operations, store, maintainer, app.IngestOptions{LeaseDuration: time.Nanosecond})
	if err != nil {
		t.Fatalf("new ingest service: %v", err)
	}
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("retry outcome")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	claim := claimReady(t, store, submission.Operation.Key.Scope)
	first, err := service.RunToTerminal(ctx, claim)
	if !errors.Is(err, errOutcomeUnavailable) {
		t.Fatalf("first run error = %v, want outcome failure", err)
	}
	if first.Operation.Status != knowl.StatusApplying || first.Commit == nil {
		t.Fatalf("first result = %#v, want retryable canonical commit", first)
	}
	restartedWorkspace, err := contentfs.New(workspace.Root())
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	restartedService, err := app.NewIngestService(restartedWorkspace, operations, store, maintainer, app.IngestOptions{LeaseDuration: time.Nanosecond})
	if err != nil {
		t.Fatalf("recreate ingest service: %v", err)
	}
	second, err := restartedService.RunToTerminal(ctx, claim)
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if second.Operation.Status != knowl.StatusCommitted || second.Commit == nil || second.Commit.Generation != first.Commit.Generation {
		t.Fatalf("retry result = %#v, want same committed generation", second)
	}
}

func TestRunToTerminalKeepsActiveApplyLeaseRetryable(t *testing.T) {
	ctx := context.Background()
	_, store, service, _ := newWorkflow(t, false, nil)
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("leased operation")))
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if err := store.MarkApplying(ctx, planned.Operation.ID, knowl.Lease{
		Token: "active-apply", ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatalf("mark applying: %v", err)
	}
	result, err := service.RunToTerminal(ctx, claimReady(t, store, planned.Operation.Key.Scope))
	if !errors.Is(err, app.ErrApplyLeaseConflict) {
		t.Fatalf("runner error = %v, want apply lease conflict", err)
	}
	operation, readErr := store.Operation(ctx, planned.Operation.Key.Scope, planned.Operation.ID)
	if readErr != nil {
		t.Fatalf("read operation: %v", readErr)
	}
	if result.Operation.Status != knowl.StatusApplying || operation.Status != knowl.StatusApplying || operation.Failure != nil {
		t.Fatalf("leased operation = %#v / %#v, want retryable applying", result.Operation, operation)
	}
}

func TestRunToTerminalResumesExpiredApplyingAfterServiceRestart(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, maintainer := newWorkflow(t, false, nil)
	planned, err := service.Ingest(ctx, sourceEnvelope([]byte("expired applying")))
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if err := store.MarkApplying(ctx, planned.Operation.ID, knowl.Lease{
		Token: "crashed-owner", ExpiresAt: time.Unix(1, 0).UTC(),
	}); err != nil {
		t.Fatalf("persist crashed applying state: %v", err)
	}
	restartedWorkspace, err := contentfs.New(workspace.Root())
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	restartedService, err := app.NewIngestService(restartedWorkspace, store, store, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatalf("recreate ingest service: %v", err)
	}
	result, err := restartedService.RunToTerminal(ctx, claimReady(t, store, planned.Operation.Key.Scope))
	if err != nil {
		t.Fatalf("resume applying operation: %v", err)
	}
	if result.Operation.Status != knowl.StatusCommitted || result.Commit == nil {
		t.Fatalf("resumed applying result = %#v, want committed", result)
	}
	if maintainer.calls() != 1 {
		t.Fatalf("resumed applying maintainer calls = %d, want no replay", maintainer.calls())
	}
}

func TestRunToTerminalCancellationDoesNotFailOperation(t *testing.T) {
	ctx := context.Background()
	_, store, service, _ := newWorkflow(t, false, nil)
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("cancelled operation")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	claim := claimReady(t, store, submission.Operation.Key.Scope)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := service.RunToTerminal(cancelled, claim); !errors.Is(err, context.Canceled) {
		t.Fatalf("runner error = %v, want context cancellation", err)
	}
	operation, err := store.Operation(ctx, submission.Operation.Key.Scope, submission.Operation.ID)
	if err != nil {
		t.Fatalf("read operation: %v", err)
	}
	if operation.Status != knowl.StatusReceived || operation.Failure != nil {
		t.Fatalf("cancelled operation = %#v, want retryable received", operation)
	}
}

func TestAutoApplyIsExplicit(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, maintainer := newWorkflow(t, true, nil)
	_ = workspace
	_ = store
	_ = maintainer
	result, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("auto apply ingest: %v", err)
	}
	if result.Operation.Status != knowl.StatusCommitted || result.Commit == nil {
		t.Fatalf("auto apply result = %#v, want committed result", result)
	}
}

func TestAutoApplyCommitsValidSubsetAndPersistsDiagnostics(t *testing.T) {
	ctx := context.Background()
	var goodBefore, rejectedBefore []byte
	workspace, store, service, _ := newWorkflow(t, true, nil, func(schema knowl.SchemaDocument) knowl.ModelEditPlan {
		return knowl.ModelEditPlan{
			SchemaDigest: schema.Digest,
			SourceRefs:   []string{testSourceRef, "fixture:missing@1"},
			Edits: []knowl.FileEdit{
				{Path: testGoodPagePath, ExpectedDigest: digest(goodBefore), Content: []byte("---\nid: entities/good\ntitle: Good\ntype: entity\ndescription: Valid maintained page.\ntags: [good]\nsource_refs:\n  - " + testSourceRef + "\n---\n# Good\n\nupdated\n")},
				{Path: testRejectedPagePath, ExpectedDigest: digest(rejectedBefore), Content: []byte("---\nid: entities/rejected\ntitle: Rejected\ntype: entity\ndescription: Candidate with unavailable evidence.\ntags: [rejected]\nsource_refs:\n  - fixture:missing@1\n---\n# Rejected\n\nmust not publish\n")},
			},
		}
	})
	goodBefore = []byte("---\nid: entities/good\ntitle: Good\ntype: entity\nsource_refs:\n  - " + testSourceRef + "\n---\n# Good\n\nold\n")
	rejectedBefore = []byte("---\nid: entities/rejected\ntitle: Rejected\ntype: entity\nsource_refs:\n  - " + testSourceRef + "\n---\n# Rejected\n\npreserved\n")
	for target, content := range map[string][]byte{
		testGoodPagePath: goodBefore, testRejectedPagePath: rejectedBefore,
	} {
		if err := os.WriteFile(filepath.Join(workspace.Root(), filepath.FromSlash(target)), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	indexPath := filepath.Join(workspace.Root(), "wiki", "index.md")
	indexContent, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	indexContent = append(indexContent, []byte("\n* [Good](entities/good.md)\n* [Rejected](entities/rejected.md)\n")...)
	if err := os.WriteFile(indexPath, indexContent, 0o600); err != nil {
		t.Fatal(err)
	}

	// Project the real existing fixtures so their complete snapshots are selected.
	if _, err := workspace.AcceptSource(ctx, sourceEnvelope([]byte("source text"))); err != nil {
		t.Fatal(err)
	}
	fixtureSnapshot, err := workspace.Snapshot(ctx, testSourceScope)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rebuild(ctx, fixtureSnapshot); err != nil {
		t.Fatal(err)
	}
	result, err := service.Ingest(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("ingest mixed plan: %v", err)
	}
	wantDiagnostics := []knowl.MaintenanceDiagnostic{{Code: knowl.DiagnosticCitationUnknownSource, Path: testRejectedPagePath}}
	if result.Operation.Status != knowl.StatusCommitted || result.Commit == nil || !slices.Equal(result.Operation.Diagnostics, wantDiagnostics) || !slices.Equal(result.Commit.Diagnostics, wantDiagnostics) {
		t.Fatalf("mixed result = %#v", result)
	}
	durable, err := store.Operation(ctx, testSourceScope, result.Operation.ID)
	if err != nil || !slices.Equal(durable.Diagnostics, wantDiagnostics) {
		t.Fatalf("durable operation = %#v, error = %v", durable, err)
	}
	rejectedAfter, err := os.ReadFile(filepath.Join(workspace.Root(), "wiki", "entities", "rejected.md"))
	if err != nil || !slices.Equal(rejectedAfter, rejectedBefore) {
		t.Fatalf("rejected canonical content = %q, error = %v", rejectedAfter, err)
	}
	results, err := store.Search(ctx, testSourceScope, "updated", knowl.ReadLimits{Pages: 5, Characters: 1000}, nil)
	if err != nil || len(results) != 1 || results[0].ID != "entities/good" {
		t.Fatalf("projected valid subset = %#v, error = %v", results, err)
	}
}

func TestIngestReportsDiagnosticsWhenEveryEditIsRejected(t *testing.T) {
	ctx := context.Background()
	_, store, service, _ := newWorkflow(t, true, nil, func(schema knowl.SchemaDocument) knowl.ModelEditPlan {
		return knowl.ModelEditPlan{
			SchemaDigest: schema.Digest,
			SourceRefs:   []string{testSourceRef, "fixture:missing@1"},
			Edits:        []knowl.FileEdit{{Path: testRejectedPagePath, Content: []byte("---\nid: entities/rejected\ntitle: Rejected\ntype: entity\ndescription: Candidate with unavailable evidence.\ntags: [rejected]\nsource_refs:\n  - fixture:missing@1\n---\n# Rejected\n\nmust not publish\n")}},
		}
	})
	want := []knowl.MaintenanceDiagnostic{
		{Code: knowl.DiagnosticCitationUnknownSource, Path: testRejectedPagePath},
		{Code: knowl.DiagnosticCatalogDependencyReject, Path: testRootCatalogPath, Target: "entities/rejected.md"},
	}

	result, err := service.Ingest(ctx, sourceEnvelope([]byte("rejected source text")))
	if !errors.Is(err, contentfs.ErrContentInvalid) {
		t.Fatalf("Ingest() error = %v, want content invalid", err)
	}
	if result.Operation.Status != knowl.StatusFailed || !slices.Equal(result.Operation.Diagnostics, want) {
		t.Fatalf("Ingest() operation = %#v, want failed with diagnostics %#v", result.Operation, want)
	}
	if !slices.Equal(result.Staged.Diagnostics, want) {
		t.Fatalf("Ingest() staged diagnostics = %#v, want %#v", result.Staged.Diagnostics, want)
	}
	durable, readErr := store.Operation(ctx, testSourceScope, result.Operation.ID)
	if readErr != nil || durable.Status != knowl.StatusFailed {
		t.Fatalf("durable operation = %#v, error = %v", durable, readErr)
	}
}

func TestSubmitReservesWithoutPlanningAndMarksReplay(t *testing.T) {
	ctx := context.Background()
	_, _, service, maintainer := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("source text"))

	first, err := service.Submit(ctx, envelope)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if !first.NeedsExecution() || first.Operation.Status != knowl.StatusReceived {
		t.Fatalf("first submission = %#v, want new received operation", first.Operation)
	}
	if maintainer.calls() != 0 {
		t.Fatalf("maintainer calls after submit = %d, want 0", maintainer.calls())
	}

	second, err := service.Submit(ctx, envelope)
	if err != nil {
		t.Fatalf("replay submit: %v", err)
	}
	if second.NeedsExecution() || second.Operation.ID != first.Operation.ID {
		t.Fatalf("replayed submission = %#v, want existing operation", second.Operation)
	}
}

func TestReserveAcceptedUsesExistingRawAndDurableOperationIdentity(t *testing.T) {
	ctx := context.Background()
	workspace, store, publicService, maintainer := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("configured source text"))
	accepted, err := workspace.AcceptSource(ctx, envelope)
	if err != nil {
		t.Fatalf("accept legacy raw source: %v", err)
	}
	document := knowl.SourceDocument{
		SourceID: testConfiguredSourceID, DocumentID: "docs/Привет.md", Revision: envelope.Version.Version,
		URI: "file:///srv/wiki/docs/%D0%9F%D1%80%D0%B8%D0%B2%D0%B5%D1%82.md",
	}
	content := &rejectingAcceptStore{Workspace: workspace}
	queue, err := app.NewIngestService(content, store, store, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatalf("new accepted-source queue: %v", err)
	}
	request := app.AcceptedMaintenanceRequest{Source: accepted, SourceDocument: document, ContentType: accepted.MediaType}

	first, err := queue.ReserveAccepted(ctx, request)
	if err != nil {
		t.Fatalf("reserve accepted source: %v", err)
	}
	if first.OperationID == "" || first.Replayed {
		t.Fatalf("first reservation = %#v, want new operation", first)
	}
	if content.acceptCalls != 0 {
		t.Fatalf("accepted reservation called AcceptSource %d times", content.acceptCalls)
	}
	descriptor, err := store.Execution(ctx, accepted.Scope, first.OperationID)
	if err != nil {
		t.Fatalf("read accepted execution descriptor: %v", err)
	}
	if descriptor.Source.SourceDocument != document {
		t.Fatalf("durable source document = %#v, want %#v", descriptor.Source.SourceDocument, document)
	}

	replay, err := queue.ReserveAccepted(ctx, request)
	if err != nil {
		t.Fatalf("replay accepted source: %v", err)
	}
	if !replay.Replayed || replay.OperationID != first.OperationID {
		t.Fatalf("replay reservation = %#v, want operation %q", replay, first.OperationID)
	}
	publicReplay, err := publicService.Submit(ctx, envelope)
	if err != nil {
		t.Fatalf("public submit identity replay: %v", err)
	}
	if publicReplay.Operation.ID != first.OperationID {
		t.Fatalf("public operation = %q, accepted operation = %q", publicReplay.Operation.ID, first.OperationID)
	}
	inspection, err := workspace.Inspect(ctx, accepted.Scope)
	if err != nil {
		t.Fatalf("inspect raw sources: %v", err)
	}
	if len(inspection.RawSources) != 1 {
		t.Fatalf("raw sources = %d, want exactly one immutable revision", len(inspection.RawSources))
	}
}

func TestAcceptedReservationsCaptureConfiguredPriority(t *testing.T) {
	ctx := t.Context()
	workspace, store, queue, _ := newWorkflow(t, false, nil)
	reserve := func(name string, priority knowl.SourcePriority) knowl.OperationID {
		t.Helper()
		envelope := sourceEnvelope([]byte(name))
		envelope.Source.ID = name
		raw, err := workspace.AcceptSource(ctx, envelope)
		if err != nil {
			t.Fatal(err)
		}
		document := knowl.SourceDocument{SourceID: testConfiguredSourceID, DocumentID: knowl.DocumentID(name), Revision: raw.Version.Version, URI: "file:///srv/wiki/" + name}
		job, err := queue.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{Source: raw, SourceDocument: document, ContentType: raw.MediaType, Priority: priority})
		if err != nil {
			t.Fatal(err)
		}
		return job.OperationID
	}
	normal := reserve("earlier.md", knowl.SourcePriorityNormal)
	high := reserve("later.md", knowl.SourcePriorityHigh)
	if got := reserve("later.md", knowl.SourcePriorityNormal); got != high {
		t.Fatalf("replay=%q, want=%q", got, high)
	}
	laterNormal := reserve("last.md", knowl.SourcePriorityNormal)
	ready, err := store.ResumeReady(ctx, "local", 3)
	if err != nil || !reflect.DeepEqual(ready, []knowl.OperationID{high, normal, laterNormal}) {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
}

func TestReserveAcceptedReconcilesMaintenanceGenerationSafely(t *testing.T) {
	tests := []struct {
		name        string
		terminal    string
		wantOutcome app.MaintenanceOutcome
		wantNew     bool
	}{
		{name: string(knowl.StatusCommitted), terminal: string(knowl.StatusCommitted), wantOutcome: app.MaintenanceQueued, wantNew: true},
		{name: "source failure", terminal: "source", wantOutcome: app.MaintenanceQueued, wantNew: true},
		{name: "provider failure", terminal: testProviderFailureClass, wantOutcome: app.MaintenanceManualGate},
		{name: "staging failure", terminal: "staging", wantOutcome: app.MaintenanceManualGate},
		{name: "unknown failure", terminal: "unknown", wantOutcome: app.MaintenanceManualGate},
		{name: "nonterminal", wantOutcome: app.MaintenanceManualGate},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			workspace, store, original, maintainer := newWorkflow(t, false, nil)
			envelope := sourceEnvelope([]byte("generation reconciliation"))
			accepted, err := workspace.AcceptSource(ctx, envelope)
			if err != nil {
				t.Fatal(err)
			}
			document := knowl.SourceDocument{
				SourceID: testConfiguredSourceID, DocumentID: "docs/generation.md", Revision: envelope.Version.Version,
				URI: "file:///srv/wiki/docs/generation.md",
			}
			first, err := original.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{Source: accepted, SourceDocument: document, ContentType: accepted.MediaType})
			if err != nil {
				t.Fatal(err)
			}
			switch test.terminal {
			case string(knowl.StatusCommitted):
				if err := store.SavePlan(ctx, first.OperationID, knowl.PlanSummary{Digest: strings.Repeat("d", 64)}); err != nil {
					t.Fatal(err)
				}
				if err := store.MarkApplying(ctx, first.OperationID, knowl.Lease{Token: "generation-test", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				if err := store.CommitOutcome(ctx, first.OperationID, knowl.ContentCommit{OperationID: string(first.OperationID), Generation: "commit-1"}); err != nil {
					t.Fatal(err)
				}
			case "":
			default:
				if err := store.Fail(ctx, first.OperationID, knowl.Failure{Class: test.terminal, OperationID: string(first.OperationID)}); err != nil {
					t.Fatal(err)
				}
			}

			limits := app.DefaultReadLimits()
			limits.Characters++
			current, err := app.NewIngestService(workspace, store, store, maintainer, app.IngestOptions{ReadLimits: limits})
			if err != nil {
				t.Fatal(err)
			}
			request := app.AcceptedMaintenanceRequest{
				Source: accepted, SourceDocument: document, ContentType: accepted.MediaType,
				PreviousMaintenanceRevision: accepted.Version.Version,
				PreviousOperationID:         first.OperationID,
				PreviousGeneration:          first.Generation,
			}
			decision, err := current.ReserveAccepted(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Outcome != test.wantOutcome {
				t.Fatalf("decision = %#v, want outcome %q", decision, test.wantOutcome)
			}
			if test.wantNew {
				if decision.OperationID == first.OperationID || decision.Generation == first.Generation {
					t.Fatalf("new generation decision = %#v, previous %#v", decision, first)
				}
				replay, replayErr := current.ReserveAccepted(ctx, request)
				if replayErr != nil || replay.OperationID != decision.OperationID || replay.Outcome != app.MaintenanceReplayed {
					t.Fatalf("current generation replay = %#v, %v", replay, replayErr)
				}
			} else if decision.OperationID != first.OperationID || decision.Generation != first.Generation {
				t.Fatalf("manual gate changed historical identity: %#v, previous %#v", decision, first)
			}
		})
	}
}

func TestReserveAcceptedConvergesMatchingGeneration(t *testing.T) {
	ctx := context.Background()
	workspace, store, service, _ := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("matching generation"))
	accepted, err := workspace.AcceptSource(ctx, envelope)
	if err != nil {
		t.Fatal(err)
	}
	document := knowl.SourceDocument{SourceID: testConfiguredSourceID, DocumentID: "docs/converged.md", Revision: envelope.Version.Version, URI: "file:///srv/wiki/docs/converged.md"}
	first, err := service.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{Source: accepted, SourceDocument: document, ContentType: accepted.MediaType})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlan(ctx, first.OperationID, knowl.PlanSummary{Digest: strings.Repeat("d", 64)}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkApplying(ctx, first.OperationID, knowl.Lease{Token: "convergence-test", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitOutcome(ctx, first.OperationID, knowl.ContentCommit{OperationID: string(first.OperationID), Generation: "commit-1"}); err != nil {
		t.Fatal(err)
	}
	decision, err := service.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{
		Source: accepted, SourceDocument: document, ContentType: accepted.MediaType,
		PreviousMaintenanceRevision: accepted.Version.Version, PreviousOperationID: first.OperationID, PreviousGeneration: first.Generation,
	})
	if err != nil || decision.Outcome != app.MaintenanceConverged || decision.OperationID != first.OperationID {
		t.Fatalf("matching generation decision = %#v, %v", decision, err)
	}
}

func TestReserveAcceptedRejectsInvalidOrBinaryRequestsBeforeReservation(t *testing.T) {
	ctx := context.Background()
	workspace, store, _, maintainer := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("configured source text"))
	accepted, err := workspace.AcceptSource(ctx, envelope)
	if err != nil {
		t.Fatalf("accept raw source: %v", err)
	}
	content := &rejectingAcceptStore{Workspace: workspace}
	queue, err := app.NewIngestService(content, store, store, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatalf("new accepted-source queue: %v", err)
	}
	document := knowl.SourceDocument{SourceID: testConfiguredSourceID, DocumentID: "docs/page.md", Revision: "wrong", URI: "file:///srv/wiki/docs/page.md"}
	if _, err := queue.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{Source: accepted, SourceDocument: document, ContentType: accepted.MediaType}); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("mismatched revision error = %v, want source invalid", err)
	}
	document.Revision = accepted.Version.Version
	if _, err := queue.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{Source: accepted, SourceDocument: document, ContentType: "application/octet-stream"}); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("binary content error = %v, want source invalid", err)
	}
	persisted := accepted
	persisted.SourceDocument = document
	conflict := document
	conflict.DocumentID = "docs/other.md"
	conflict.URI = "file:///srv/wiki/docs/other.md"
	if _, err := queue.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{Source: persisted, SourceDocument: conflict, ContentType: persisted.MediaType}); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("provenance conflict error = %v, want source invalid", err)
	}
	ready, err := store.ResumeReady(ctx, accepted.Scope, 10)
	if err != nil {
		t.Fatalf("inspect operations after rejection: %v", err)
	}
	if len(ready) != 0 || content.acceptCalls != 0 {
		t.Fatalf("invalid request mutated queue/raw: ready=%v accepts=%d", ready, content.acceptCalls)
	}
}

func TestReserveAcceptedReturnsReservationFailureWithoutRawReplay(t *testing.T) {
	ctx := context.Background()
	workspace, store, _, maintainer := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("configured source text"))
	accepted, err := workspace.AcceptSource(ctx, envelope)
	if err != nil {
		t.Fatalf("accept raw source: %v", err)
	}
	document := knowl.SourceDocument{
		SourceID: testConfiguredSourceID, DocumentID: "docs/page.md", Revision: accepted.Version.Version,
		URI: "file:///srv/wiki/docs/page.md",
	}
	wantErr := errors.New("reservation unavailable")
	operations := &failingReservationStore{OperationStore: store, err: wantErr}
	content := &rejectingAcceptStore{Workspace: workspace}
	queue, err := app.NewIngestService(content, operations, store, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatalf("new failing accepted-source queue: %v", err)
	}
	_, err = queue.ReserveAccepted(ctx, app.AcceptedMaintenanceRequest{
		Source: accepted, SourceDocument: document, ContentType: accepted.MediaType,
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("reservation error = %v, want injected failure", err)
	}
	if content.acceptCalls != 0 || operations.reserveCalls != 1 {
		t.Fatalf("failure calls: accepts=%d reserves=%d", content.acceptCalls, operations.reserveCalls)
	}
	ready, err := store.ResumeReady(ctx, accepted.Scope, 10)
	if err != nil {
		t.Fatalf("inspect operations after reservation failure: %v", err)
	}
	inspection, inspectErr := workspace.Inspect(ctx, accepted.Scope)
	if inspectErr != nil {
		t.Fatalf("inspect raw after reservation failure: %v", inspectErr)
	}
	if len(ready) != 0 || len(inspection.RawSources) != 1 {
		t.Fatalf("failure state: ready=%v raw=%d, want no operation and one raw revision", ready, len(inspection.RawSources))
	}
}

func TestReserveAcceptedRecoversMissingPreviousOperation(t *testing.T) {
	ctx := context.Background()
	workspace, store, _, maintainer := newWorkflow(t, false, nil)
	envelope := sourceEnvelope([]byte("missing previous operation"))
	accepted, err := workspace.AcceptSource(ctx, envelope)
	if err != nil {
		t.Fatal(err)
	}
	document := knowl.SourceDocument{
		SourceID: testConfiguredSourceID, DocumentID: "docs/missing-operation.md", Revision: accepted.Version.Version,
		URI: "file:///srv/wiki/docs/missing-operation.md",
	}
	missingID := knowl.OperationID("missing-operation")
	operations := &missingOperationStore{OperationStore: store, missingID: missingID}
	content := &rejectingAcceptStore{Workspace: workspace}
	queue, err := app.NewIngestService(content, operations, store, maintainer, app.IngestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	request := app.AcceptedMaintenanceRequest{
		Source: accepted, SourceDocument: document, ContentType: accepted.MediaType,
		PreviousMaintenanceRevision: accepted.Version.Version,
		PreviousOperationID:         missingID,
		PreviousGeneration:          strings.Repeat("a", 64),
	}
	first, err := queue.ReserveAccepted(ctx, request)
	if err != nil || first.Outcome != app.MaintenanceQueued || first.Replayed || first.OperationID == missingID {
		t.Fatalf("missing operation recovery = %#v, err = %v", first, err)
	}
	replay, err := queue.ReserveAccepted(ctx, request)
	if err != nil || replay.Outcome != app.MaintenanceReplayed || !replay.Replayed || replay.OperationID != first.OperationID {
		t.Fatalf("missing operation replay = %#v, err = %v", replay, err)
	}
	if content.acceptCalls != 0 {
		t.Fatalf("raw source accept calls = %d, want 0", content.acceptCalls)
	}
}

func TestExecutePassesBoundedSourceSummaryToContextSelection(t *testing.T) {
	ctx := context.Background()
	index := &recordingContextIndex{}
	workspace, store, service, maintainer := newWorkflow(t, false, index)
	_ = workspace
	_ = store
	_ = maintainer
	envelope := sourceEnvelope([]byte("preamble\n\n## Badger session decision\nbody"))
	if _, err := service.Ingest(ctx, envelope); err != nil {
		t.Fatalf("Ingest(): %v", err)
	}
	want := knowl.SourceSummary{Source: envelope.Source, Version: envelope.Version, Title: "Badger session decision", Headings: []string{"Badger session decision"}, Body: "preamble\nbody"}
	if !reflect.DeepEqual(index.summary, want) {
		t.Fatalf("SelectContext() summary = %#v, want %#v", index.summary, want)
	}
}

func TestExecuteKeepsReadDeadlineOutOfMaintainerPlan(t *testing.T) {
	ctx := context.Background()
	workspace, err := contentfs.New(t.TempDir())
	if err != nil {
		t.Fatalf("new workspace: %v", err)
	}
	if err := workspace.Init(); err != nil {
		t.Fatalf("init workspace: %v", err)
	}
	store, err := sqlite.Open(ctx, filepath.Join(workspace.Root(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	content := &deadlineContentStore{Workspace: workspace}
	maintainer := &deadlineMaintainer{}
	service, err := app.NewIngestService(content, store, store, maintainer, app.IngestOptions{
		ReadLimits: knowl.ReadLimits{Pages: 20, Bytes: 4 << 20, Characters: 32 << 10, Depth: 8, Deadline: time.Second},
	})
	if err != nil {
		t.Fatalf("new ingest service: %v", err)
	}
	submission, err := service.Submit(ctx, sourceEnvelope([]byte("source text")))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if !content.schemaHasDeadline {
		t.Fatal("schema read did not receive the read deadline")
	}
	if _, err := service.Execute(ctx, submission); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !content.sourceHasDeadline {
		t.Fatal("source read did not receive the read deadline")
	}
	if !maintainer.hasDeadline || !maintainer.deadline.After(content.sourceDeadline) || time.Until(maintainer.deadline) <= time.Minute || time.Until(maintainer.deadline) > app.MaxCorrectionDeadline {
		t.Fatal("maintainer did not receive its separate bounded planning deadline")
	}
}

const (
	testSourceRef            = "fixture:source-1@1"
	testSourceAdapter        = "fixture"
	testPlainMediaType       = "text/plain"
	testOperationsName       = "operations"
	testConfiguredSourceID   = "configured-wiki"
	testGoodPagePath         = "wiki/entities/good.md"
	testRejectedPagePath     = "wiki/entities/rejected.md"
	testProviderFailureClass = "provider"
)

var (
	planPageContent       = []byte("---\nid: entities/one\ntitle: One\ntype: entity\ndescription: Primary fixture entity.\ntags: [fixture]\nsource_refs:\n  - " + testSourceRef + "\n---\n# One\n\n[Two](two.md)\n")
	planSupportingContent = []byte("---\nid: entities/two\ntitle: Two\ntype: entity\ndescription: Supporting fixture entity.\ntags: [fixture]\nsource_refs:\n  - " + testSourceRef + "\n---\n# Two\n")
)

type countingMaintainer struct {
	mu      sync.Mutex
	plan    knowl.ModelEditPlan
	factory func(knowl.SchemaDocument) knowl.ModelEditPlan
	counter int
	schema  string
}

type deadlineContentStore struct {
	*contentfs.Workspace
	sourceDeadline    time.Time
	schemaHasDeadline bool
	sourceHasDeadline bool
}

type rejectingAcceptStore struct {
	*contentfs.Workspace
	acceptCalls int
}

type failingReservationStore struct {
	app.OperationStore
	err          error
	reserveCalls int
}

type missingOperationStore struct {
	app.OperationStore
	missingID knowl.OperationID
}

func (store *missingOperationStore) Operation(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.Operation, error) {
	if id == store.missingID {
		return knowl.Operation{}, app.ErrOperationNotFound
	}
	return store.OperationStore.Operation(ctx, scope, id)
}

func (store *failingReservationStore) Reserve(context.Context, knowl.OperationKey, knowl.OperationMeta) (app.OperationReservation, error) {
	store.reserveCalls++
	return app.OperationReservation{}, store.err
}

func (store *rejectingAcceptStore) AcceptSource(context.Context, knowl.SourceEnvelope) (knowl.AcceptedSource, error) {
	store.acceptCalls++
	return knowl.AcceptedSource{}, errors.New("AcceptSource must not be called")
}

func (store *deadlineContentStore) Schema(ctx context.Context, scope knowl.ScopeRef) (knowl.SchemaDocument, error) {
	_, store.schemaHasDeadline = ctx.Deadline()
	return store.Workspace.Schema(ctx, scope)
}

func (store *deadlineContentStore) ReadSource(ctx context.Context, source knowl.AcceptedSource, limits knowl.ReadLimits) ([]byte, error) {
	store.sourceDeadline, store.sourceHasDeadline = ctx.Deadline()
	return store.Workspace.ReadSource(ctx, source, limits)
}

type deadlineMaintainer struct {
	hasDeadline bool
	deadline    time.Time
}

type classifiedFailureMaintainer struct{ err error }

func (maintainer classifiedFailureMaintainer) Plan(context.Context, knowl.MaintenanceInput) (knowl.ModelEditPlan, error) {
	return knowl.ModelEditPlan{}, maintainer.err
}

type classifiedTestError struct {
	class     string
	reason    string
	retryable bool
}

func (failure classifiedTestError) Error() string         { return failure.reason }
func (failure classifiedTestError) FailureClass() string  { return failure.class }
func (failure classifiedTestError) FailureReason() string { return failure.reason }
func (failure classifiedTestError) Retryable() bool       { return failure.retryable }

func (maintainer *deadlineMaintainer) Plan(ctx context.Context, input knowl.MaintenanceInput) (knowl.ModelEditPlan, error) {
	maintainer.deadline, maintainer.hasDeadline = ctx.Deadline()
	return withRootCatalog(input, knowl.ModelEditPlan{
		SchemaDigest: input.Schema.Digest,
		SourceRefs:   []string{testSourceRef},
		Edits: []knowl.FileEdit{
			{Path: testPagePath, Content: planPageContent},
			{Path: testPageTwoPath, Content: planSupportingContent},
		},
	}), nil
}

func (maintainer *countingMaintainer) Plan(_ context.Context, input knowl.MaintenanceInput) (knowl.ModelEditPlan, error) {
	maintainer.mu.Lock()
	defer maintainer.mu.Unlock()
	maintainer.counter++
	maintainer.schema = input.Schema.Digest
	if maintainer.factory != nil {
		return withRootCatalog(input, maintainer.factory(input.Schema)), nil
	}
	return withRootCatalog(input, maintainer.plan), nil
}

func withRootCatalog(input knowl.MaintenanceInput, plan knowl.ModelEditPlan) knowl.ModelEditPlan {
	if len(plan.Edits) == 0 {
		return plan
	}
	for _, addition := range plan.CatalogAdditions {
		if addition.Path == testRootCatalogPath {
			return plan
		}
	}
	for _, edit := range plan.Edits {
		if edit.Path == testRootCatalogPath {
			return plan
		}
	}
	for _, catalog := range input.Catalogs {
		if catalog.Path != testRootCatalogPath {
			continue
		}
		children := make([]string, 0, len(plan.Edits))
		for _, edit := range plan.Edits {
			if strings.HasPrefix(edit.Path, "wiki/") && strings.HasSuffix(edit.Path, ".md") && !strings.HasSuffix(edit.Path, "/index.md") {
				children = append(children, edit.Path)
			}
		}
		plan.CatalogAdditions = append(append([]knowl.CatalogAddition(nil), plan.CatalogAdditions...), knowl.CatalogAddition{Path: catalog.Path, ExpectedDigest: catalog.Digest, Children: children})
		break
	}
	return plan
}

func (maintainer *countingMaintainer) schemaDigest() string {
	maintainer.mu.Lock()
	defer maintainer.mu.Unlock()
	return maintainer.schema
}

func (maintainer *countingMaintainer) calls() int {
	maintainer.mu.Lock()
	defer maintainer.mu.Unlock()
	return maintainer.counter
}

type failingIndex struct{}

type recordingContextIndex struct {
	summary knowl.SourceSummary
}

func (index *recordingContextIndex) SelectContext(_ context.Context, _ knowl.ScopeRef, summary knowl.SourceSummary, _ knowl.ReadLimits) ([]knowl.PageID, error) {
	index.summary = summary
	return nil, nil
}
func (*recordingContextIndex) Search(context.Context, knowl.ScopeRef, string, knowl.ReadLimits, []knowl.SourceID) ([]knowl.PageReference, error) {
	return nil, nil
}
func (*recordingContextIndex) Links(context.Context, knowl.ScopeRef, knowl.PageID, knowl.ReadLimits) ([]knowl.LinkReference, error) {
	return nil, nil
}
func (*recordingContextIndex) Project(context.Context, knowl.ContentCommit) error { return nil }
func (*recordingContextIndex) Rebuild(context.Context, knowl.WorkspaceSnapshot) error {
	return nil
}

func (failingIndex) SelectContext(context.Context, knowl.ScopeRef, knowl.SourceSummary, knowl.ReadLimits) ([]knowl.PageID, error) {
	return nil, nil
}
func (failingIndex) Search(context.Context, knowl.ScopeRef, string, knowl.ReadLimits, []knowl.SourceID) ([]knowl.PageReference, error) {
	return nil, nil
}
func (failingIndex) Links(context.Context, knowl.ScopeRef, knowl.PageID, knowl.ReadLimits) ([]knowl.LinkReference, error) {
	return nil, nil
}
func (failingIndex) Project(context.Context, knowl.ContentCommit) error {
	return errors.New("projection unavailable")
}
func (failingIndex) Rebuild(context.Context, knowl.WorkspaceSnapshot) error {
	return errors.New("projection unavailable")
}

type failOnceProjectionIndex struct {
	mu     sync.Mutex
	failed bool
}

func (*failOnceProjectionIndex) SelectContext(context.Context, knowl.ScopeRef, knowl.SourceSummary, knowl.ReadLimits) ([]knowl.PageID, error) {
	return nil, nil
}

func (*failOnceProjectionIndex) Search(context.Context, knowl.ScopeRef, string, knowl.ReadLimits, []knowl.SourceID) ([]knowl.PageReference, error) {
	return nil, nil
}

func (*failOnceProjectionIndex) Links(context.Context, knowl.ScopeRef, knowl.PageID, knowl.ReadLimits) ([]knowl.LinkReference, error) {
	return nil, nil
}

func (index *failOnceProjectionIndex) Project(context.Context, knowl.ContentCommit) error {
	index.mu.Lock()
	defer index.mu.Unlock()
	if !index.failed {
		index.failed = true
		return errors.New("projection unavailable")
	}
	return nil
}

func (*failOnceProjectionIndex) Rebuild(context.Context, knowl.WorkspaceSnapshot) error { return nil }

var errOutcomeUnavailable = errors.New("outcome unavailable")

type failOnceOutcomeStore struct {
	app.OperationStore
	mu     sync.Mutex
	failed bool
}

func (store *failOnceOutcomeStore) CommitOutcome(ctx context.Context, id knowl.OperationID, commit knowl.ContentCommit) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.failed {
		store.failed = true
		return errOutcomeUnavailable
	}
	return store.OperationStore.CommitOutcome(ctx, id, commit)
}

func newWorkflow(t *testing.T, autoApply bool, indexOverride app.SearchIndex, factory ...func(knowl.SchemaDocument) knowl.ModelEditPlan) (*contentfs.Workspace, *sqlite.Store, *app.IngestService, *countingMaintainer) {
	t.Helper()
	return newWorkflowWithOptions(t, app.IngestOptions{AutoApply: autoApply}, indexOverride, factory...)
}

func newWorkflowWithOptions(t *testing.T, options app.IngestOptions, indexOverride app.SearchIndex, factory ...func(knowl.SchemaDocument) knowl.ModelEditPlan) (*contentfs.Workspace, *sqlite.Store, *app.IngestService, *countingMaintainer) {
	t.Helper()
	workspace, err := contentfs.New(t.TempDir())
	if err != nil {
		t.Fatalf("new workspace: %v", err)
	}
	if err := workspace.Init(); err != nil {
		t.Fatalf("init workspace: %v", err)
	}
	store, err := sqlite.Open(context.Background(), filepath.Join(workspace.Root(), "state.db"))
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	schema, err := workspace.Schema(context.Background(), "local")
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	maintainer := &countingMaintainer{plan: knowl.ModelEditPlan{
		SchemaDigest: schema.Digest,
		SourceRefs:   []string{testSourceRef},
		Edits: []knowl.FileEdit{
			{Path: testPagePath, Content: planPageContent},
			{Path: "wiki/entities/two.md", Content: planSupportingContent},
		},
	}}
	if len(factory) > 0 && factory[0] != nil {
		maintainer.factory = factory[0]
	}
	if indexOverride == nil {
		indexOverride = store
	}
	service, err := app.NewIngestService(workspace, store, indexOverride, maintainer, options)
	if err != nil {
		t.Fatalf("new ingest service: %v", err)
	}
	return workspace, store, service, maintainer
}

func claimReady(t *testing.T, store *sqlite.Store, scope knowl.ScopeRef) knowl.WorkClaim {
	t.Helper()
	claim, err := store.ClaimReady(context.Background(), scope, knowl.WorkLease{
		Token:     "test-worker",
		ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("claim ready operation: %v", err)
	}
	return claim
}

func sourceEnvelope(content []byte) knowl.SourceEnvelope {
	return knowl.SourceEnvelope{
		Scope:     testSourceScope,
		Source:    knowl.SourceRef{Adapter: testSourceAdapter, ID: "source-1"},
		Version:   knowl.SourceVersion{Version: "1", Digest: digest(content)},
		MediaType: testPlainMediaType,
		Content:   content,
	}
}

func digest(content []byte) string {
	value := sha256.Sum256(content)
	return hex.EncodeToString(value[:])
}

func contains(value, want string) bool {
	for index := 0; index+len(want) <= len(value); index++ {
		if value[index:index+len(want)] == want {
			return true
		}
	}
	return false
}
