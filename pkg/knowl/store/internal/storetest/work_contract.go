// Package storetest provides shared behavioral contracts for operational stores.
package storetest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/types"
)

const (
	testFixtureValue      = "fixture"
	testMarkdownMediaType = "text/markdown"
)

// WorkHarness supplies engine-specific lifecycle and fault controls to the
// shared resumable-work contract.
type WorkHarness struct {
	InvalidateDescriptor func(*testing.T, knowl.OperationID)
	Priority             func(*testing.T, knowl.OperationID) int
	Store                app.OperationStore
	OpenPeer             func(t *testing.T) app.OperationStore
	Expire               func(t *testing.T, scope knowl.ScopeRef, id knowl.OperationID)
	ReadyNow             func(t *testing.T, scope knowl.ScopeRef, id knowl.OperationID)
	WorkAttempts         func(t *testing.T, scope knowl.ScopeRef, id knowl.OperationID) int
	CorruptDiagnostics   func(t *testing.T, id knowl.OperationID, payload string)
	IsConflict           func(error) bool
	Scope                knowl.ScopeRef
}

// RunWorkContract verifies the observable resumable-work behavior shared by
// SQLite and PostgreSQL without depending on either engine's SQL details.
func RunWorkContract(t *testing.T, harness WorkHarness) {
	t.Helper()
	if harness.Store == nil || harness.OpenPeer == nil || harness.Expire == nil || harness.ReadyNow == nil || harness.WorkAttempts == nil || harness.CorruptDiagnostics == nil || harness.IsConflict == nil || harness.Scope == "" {
		t.Fatal("resumable-work harness is incomplete")
	}

	t.Run("priority_across_candidate_pages", func(t *testing.T) {
		scope := childScope(harness.Scope, "pages")
		reserve := func(name string, at int64, priority knowl.SourcePriority) knowl.OperationID {
			t.Helper()
			key, meta := Fixture(scope, name, time.Unix(at, 0))
			meta.Priority = priority
			job, err := harness.Store.Reserve(t.Context(), key, meta)
			if err != nil {
				t.Fatal(err)
			}
			return job.ID
		}
		normal := reserve("normal", 1, knowl.SourcePriorityNormal)
		for i := range 101 {
			reserve(fmt.Sprintf("normal-%03d", i), 2, knowl.SourcePriorityNormal)
			id := reserve(fmt.Sprintf("invalid-%03d", i), 3, knowl.SourcePriorityHigh)
			harness.InvalidateDescriptor(t, id)
		}
		high := reserve("valid-high", 4, knowl.SourcePriorityHigh)
		ready, err := harness.Store.ResumeReady(t.Context(), scope, 2)
		if err != nil || !reflect.DeepEqual(ready, []knowl.OperationID{high, normal}) {
			t.Fatalf("ready=%v err=%v", ready, err)
		}
		for i, want := range []knowl.OperationID{high, normal} {
			claim, err := harness.Store.ClaimReady(t.Context(), scope, futureLease(fmt.Sprintf("page-%d", i)))
			if err != nil || claim.Operation.ID != want {
				t.Fatalf("claim=%q want=%q err=%v", claim.Operation.ID, want, err)
			}
		}
	})

	t.Run("priority_retry_lease_and_terminal", func(t *testing.T) {
		ctx := t.Context()
		scope := childScope(harness.Scope, "retry-priority")
		reserve := func(name string, priority knowl.SourcePriority, at int64) app.OperationReservation {
			t.Helper()
			key, meta := Fixture(scope, name, time.Unix(at, 0))
			meta.Priority = priority
			res, err := harness.Store.Reserve(ctx, key, meta)
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		claim := func(want knowl.OperationID, token string) knowl.WorkClaim {
			t.Helper()
			got, err := harness.Store.ClaimReady(ctx, scope, futureLease(token))
			if err != nil || got.Operation.ID != want {
				t.Fatalf("claim %s = %q, want %q, err=%v", token, got.Operation.ID, want, err)
			}
			return got
		}
		retry := func(job knowl.WorkClaim) {
			t.Helper()
			failure := knowl.Failure{Class: testProviderFailureClass, Reason: testProviderFailureReason, OperationID: string(job.Operation.ID)}
			if err := harness.Store.ScheduleRetry(ctx, scope, job.Operation.ID, job.Lease.Token, failure, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		ordinary := reserve("first", knowl.SourcePriorityNormal, 1)
		held := claim(ordinary.ID, "ordinary-held")
		urgent := reserve("second", knowl.SourcePriorityHigh, 2)
		if err := harness.Store.RenewClaim(ctx, scope, ordinary.ID, held.Lease.Token, futureLease("still-held")); err != nil {
			t.Fatal(err)
		}
		firstHigh := claim(urgent.ID, "high-initial")
		retry(firstHigh)
		// Replay both reservations after their source's priority changes.
		reserve("first", knowl.SourcePriorityHigh, 1)
		reserve("second", knowl.SourcePriorityNormal, 2)
		eligible := reserve("third", knowl.SourcePriorityNormal, 3)
		normal := claim(eligible.ID, "normal-while-delayed")
		retry(normal)
		reserve("third", knowl.SourcePriorityHigh, 3)
		harness.ReadyNow(t, scope, urgent.ID)
		harness.ReadyNow(t, scope, eligible.ID)
		highRetry := claim(urgent.ID, "high-retry")
		harness.Expire(t, scope, urgent.ID)
		highReclaimed := claim(urgent.ID, "high-reclaimed")
		if highRetry.Operation.WorkAttempt != 2 || highReclaimed.Operation.WorkAttempt != 3 {
			t.Fatalf("high retry/reclaim attempts=%d/%d", highRetry.Operation.WorkAttempt, highReclaimed.Operation.WorkAttempt)
		}
		if err := harness.Store.FailClaim(ctx, scope, urgent.ID, highReclaimed.Lease.Token, knowl.Failure{Class: testProviderFailureClass, Reason: testProviderFailureReason, OperationID: string(urgent.ID)}); err != nil {
			t.Fatal(err)
		}
		freshHigh := reserve("fourth", knowl.SourcePriorityHigh, 4)
		claim(freshHigh.ID, "new-high")
		got := claim(eligible.ID, "normal-retry")
		if got.Operation.WorkAttempt != 2 {
			t.Fatalf("normal retry attempt=%d", got.Operation.WorkAttempt)
		}
	})
	t.Run("tie_break_by_operation_id_in_each_tier", func(t *testing.T) {
		scope := childScope(harness.Scope, "ties")
		var want []knowl.OperationID
		for _, priority := range []knowl.SourcePriority{knowl.SourcePriorityHigh, knowl.SourcePriorityNormal} {
			var tier []knowl.OperationID
			for _, suffix := range []string{"z", "a"} {
				key, meta := Fixture(scope, string(priority)+suffix, time.Unix(1, 0))
				meta.Priority = priority
				job, err := harness.Store.Reserve(t.Context(), key, meta)
				if err != nil {
					t.Fatal(err)
				}
				tier = append(tier, job.ID)
			}
			slices.Sort(tier)
			want = append(want, tier...)
		}
		got, err := harness.Store.ResumeReady(t.Context(), scope, len(want))
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("ready=%v, want=%v err=%v", got, want, err)
		}
		for i, id := range want {
			got, err := harness.Store.ClaimReady(t.Context(), scope, futureLease(fmt.Sprintf("tie-%d", i)))
			if err != nil || got.Operation.ID != id {
				t.Fatalf("claim=%q, want=%q, err=%v", got.Operation.ID, id, err)
			}
		}
	})
	t.Run("first_reservation_captures_priority", func(t *testing.T) {
		for i, priority := range []knowl.SourcePriority{knowl.SourcePriorityNormal, knowl.SourcePriorityHigh} {
			key, meta := Fixture(childScope(harness.Scope, "capture"), fmt.Sprintf("source-%d", i), time.Now())
			meta.Priority = priority
			first, err := harness.Store.Reserve(t.Context(), key, meta)
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				meta.Priority = knowl.SourcePriorityHigh
			} else {
				meta.Priority = knowl.SourcePriorityNormal
			}
			replay, err := harness.OpenPeer(t).Reserve(t.Context(), key, meta)
			if err != nil || replay.New || replay.ID != first.ID || harness.Priority(t, first.ID) != i {
				t.Fatalf("replay %q initial priority %q error %v", replay.ID, priority, err)
			}
		}
	})

	t.Run("reservation_replay_durability_and_redaction", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "reservation")
		key, meta := Fixture(scope, "decision", time.Unix(10, 0).UTC())
		first, err := harness.Store.Reserve(ctx, key, meta)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		wantID := knowl.OperationID(fmt.Sprintf("%s:fixture:decision@1#%s", scope, key.Version.Digest[:16]))
		if !first.New || first.ID != wantID || first.Descriptor.OperationID != first.ID {
			t.Fatalf("first reservation = %#v, want ID %q", first, wantID)
		}
		replay, err := harness.Store.Reserve(ctx, key, meta)
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
		if replay.New || replay.ID != first.ID || !reflect.DeepEqual(replay.Descriptor, first.Descriptor) {
			t.Fatalf("replayed reservation = %#v, first = %#v", replay, first)
		}

		peer := harness.OpenPeer(t)
		descriptor, err := peer.Execution(ctx, scope, first.ID)
		if err != nil {
			t.Fatalf("read descriptor from independent handle: %v", err)
		}
		if !reflect.DeepEqual(descriptor, first.Descriptor) {
			t.Fatalf("durable descriptor = %#v, want %#v", descriptor, first.Descriptor)
		}
		operation, err := peer.Operation(ctx, scope, first.ID)
		if err != nil {
			t.Fatalf("read public operation: %v", err)
		}
		encoded, err := json.Marshal(operation)
		if err != nil {
			t.Fatalf("marshal public operation: %v", err)
		}
		for _, forbidden := range []string{"schema", "descriptor", "manifest_ref", "lease", "token"} {
			if strings.Contains(string(encoded), forbidden) {
				t.Fatalf("public operation %q contains %q", encoded, forbidden)
			}
		}

		conflictKey := key
		conflictKey.Version.Digest = strings.Repeat("b", 64)
		_, conflictMeta := Fixture(scope, "decision", meta.CreatedAt)
		conflictMeta.Key = conflictKey
		conflictMeta.AcceptedSource.Version = conflictKey.Version
		if _, err := harness.Store.Reserve(ctx, conflictKey, conflictMeta); !harness.IsConflict(err) {
			t.Fatalf("conflicting immutable revision error = %v", err)
		}
		afterConflict, err := harness.Store.Execution(ctx, scope, first.ID)
		if err != nil || !reflect.DeepEqual(afterConflict, first.Descriptor) {
			t.Fatalf("descriptor after conflict = %#v, err = %v", afterConflict, err)
		}
	})

	t.Run("maintenance_generation_is_durable_and_unique", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "generation")
		firstKey, firstMeta := Fixture(scope, "decision", time.Unix(10, 0).UTC())
		firstKey.MaintenanceGeneration = strings.Repeat("b", 64)
		firstMeta.Key = firstKey
		firstMeta.MaintenanceGeneration = firstKey.MaintenanceGeneration
		first, err := harness.Store.Reserve(ctx, firstKey, firstMeta)
		if err != nil {
			t.Fatalf("reserve first generation: %v", err)
		}

		secondKey := firstKey
		secondKey.MaintenanceGeneration = strings.Repeat("c", 64)
		secondMeta := firstMeta
		secondMeta.Key = secondKey
		secondMeta.MaintenanceGeneration = secondKey.MaintenanceGeneration
		secondMeta.CreatedAt = time.Unix(20, 0).UTC()
		second, err := harness.Store.Reserve(ctx, secondKey, secondMeta)
		if err != nil {
			t.Fatalf("reserve second generation: %v", err)
		}
		if !first.New || !second.New || first.ID == second.ID {
			t.Fatalf("generation reservations = %#v / %#v", first, second)
		}

		peer := harness.OpenPeer(t)
		for _, reservation := range []app.OperationReservation{first, second} {
			operation, operationErr := peer.Operation(ctx, scope, reservation.ID)
			descriptor, descriptorErr := peer.Execution(ctx, scope, reservation.ID)
			if operationErr != nil || descriptorErr != nil ||
				operation.Key.MaintenanceGeneration != reservation.Key.MaintenanceGeneration ||
				descriptor.MaintenanceGeneration != reservation.Key.MaintenanceGeneration {
				t.Fatalf("durable generation for %q = %#v / %#v, errors %v / %v", reservation.ID, operation, descriptor, operationErr, descriptorErr)
			}
		}
	})

	t.Run("maintenance_diagnostics_are_durable_and_commit_bound", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "diagnostics")
		key, meta := Fixture(scope, "diagnostics", time.Unix(10, 0).UTC())
		reserved, err := harness.Store.Reserve(ctx, key, meta)
		if err != nil {
			t.Fatal(err)
		}
		diagnostics := []knowl.MaintenanceDiagnostic{
			{Code: knowl.DiagnosticOriginalLinkUnresolved, Path: "wiki/entities/two.md", Target: "entities/missing"},
			{Code: knowl.DiagnosticCitationUnknownSource, Path: "wiki/entities/one.md"},
			{Code: knowl.DiagnosticCitationUnknownSource, Path: "wiki/entities/one.md"},
		}
		want, err := app.NormalizeMaintenanceDiagnostics(diagnostics)
		if err != nil {
			t.Fatal(err)
		}
		summary := knowl.PlanSummary{OperationID: string(reserved.ID), Digest: strings.Repeat("d", 64), Diagnostics: diagnostics}
		if err := harness.Store.SavePlan(ctx, reserved.ID, summary); err != nil {
			t.Fatalf("save diagnostic plan: %v", err)
		}
		peer := harness.OpenPeer(t)
		planned, err := peer.Operation(ctx, scope, reserved.ID)
		if err != nil || !reflect.DeepEqual(planned.Diagnostics, want) {
			t.Fatalf("durable diagnostics = %#v, err = %v", planned.Diagnostics, err)
		}
		if err := peer.MarkApplying(ctx, reserved.ID, knowl.Lease{Token: "diagnostic-apply", ExpiresAt: time.Now().UTC().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := peer.CommitOutcome(ctx, reserved.ID, knowl.ContentCommit{OperationID: string(reserved.ID), Generation: "diagnostic-generation", Diagnostics: want[1:]}); !harness.IsConflict(err) {
			t.Fatalf("mismatched diagnostic commit error = %v", err)
		}
		if err := peer.CommitOutcome(ctx, reserved.ID, knowl.ContentCommit{OperationID: string(reserved.ID), Generation: "diagnostic-generation", Diagnostics: diagnostics}); err != nil {
			t.Fatalf("commit diagnostics: %v", err)
		}
		committed, err := harness.Store.Operation(ctx, scope, reserved.ID)
		if err != nil || committed.Status != knowl.StatusCommitted || !reflect.DeepEqual(committed.Diagnostics, want) {
			t.Fatalf("committed diagnostics = %#v, err = %v", committed, err)
		}
		harness.CorruptDiagnostics(t, reserved.ID, `[{"code":"citation.unknown_source","path":"../secret"}]`)
		if _, err := harness.Store.Operation(ctx, scope, reserved.ID); !errors.Is(err, app.ErrMaintenanceDiagnosticInvalid) {
			t.Fatalf("corrupt durable diagnostics error = %v", err)
		}
	})

	t.Run("legacy_empty_diagnostics_replay_and_finalize_commit", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "legacy-empty-diagnostics")
		key, meta := Fixture(scope, "legacy-empty-diagnostics", time.Unix(10, 0).UTC())
		reserved, err := harness.Store.Reserve(ctx, key, meta)
		if err != nil {
			t.Fatal(err)
		}
		summary := knowl.PlanSummary{OperationID: string(reserved.ID), Digest: strings.Repeat("d", 64)}
		if err := harness.Store.SavePlan(ctx, reserved.ID, summary); err != nil {
			t.Fatal(err)
		}
		harness.CorruptDiagnostics(t, reserved.ID, "")
		if err := harness.Store.SavePlan(ctx, reserved.ID, summary); err != nil {
			t.Fatalf("replay plan with legacy empty diagnostics: %v", err)
		}
		if err := harness.Store.SavePlan(ctx, reserved.ID, knowl.PlanSummary{OperationID: string(reserved.ID), Digest: strings.Repeat("x", 64)}); !harness.IsConflict(err) {
			t.Fatalf("replay plan with different digest error = %v", err)
		}
		harness.CorruptDiagnostics(t, reserved.ID, "invalid")
		if err := harness.Store.SavePlan(ctx, reserved.ID, summary); !harness.IsConflict(err) {
			t.Fatalf("replay plan with malformed diagnostics error = %v", err)
		}
		harness.CorruptDiagnostics(t, reserved.ID, "")
		if err := harness.Store.MarkApplying(ctx, reserved.ID, knowl.Lease{Token: "legacy-empty-apply", ExpiresAt: time.Now().UTC().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := harness.Store.CommitOutcome(ctx, reserved.ID, knowl.ContentCommit{OperationID: string(reserved.ID), Generation: "legacy-empty-generation"}); err != nil {
			t.Fatalf("commit legacy empty diagnostics: %v", err)
		}
	})

	t.Run("equal_readiness_tie_break_limit_and_non_mutation", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "ties")
		createdAt := time.Unix(10, 0).UTC()
		zetaKey, zetaMeta := Fixture(scope, "zeta", createdAt)
		zeta, err := harness.Store.Reserve(ctx, zetaKey, zetaMeta)
		if err != nil {
			t.Fatalf("reserve zeta: %v", err)
		}
		alphaKey, alphaMeta := Fixture(scope, "alpha", createdAt)
		alpha, err := harness.Store.Reserve(ctx, alphaKey, alphaMeta)
		if err != nil {
			t.Fatalf("reserve alpha: %v", err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			ready, err := harness.Store.ResumeReady(ctx, scope, 1)
			if err != nil || len(ready) != 1 || ready[0] != alpha.ID {
				t.Fatalf("ready inspection %d = %v, err = %v", attempt, ready, err)
			}
		}
		if attempts := harness.WorkAttempts(t, scope, alpha.ID); attempts != 0 {
			t.Fatalf("ready inspection mutated work attempts to %d", attempts)
		}
		claim, err := harness.Store.ClaimReady(ctx, scope, futureLease("tie-owner"))
		if err != nil || claim.Operation.ID != alpha.ID {
			t.Fatalf("tie-broken claim = %#v, err = %v", claim, err)
		}
		if attempts := harness.WorkAttempts(t, scope, alpha.ID); attempts != 1 {
			t.Fatalf("first claim work attempts = %d, want 1", attempts)
		}
		ready, err := harness.Store.ResumeReady(ctx, scope, 10)
		if err != nil || len(ready) != 1 || ready[0] != zeta.ID {
			t.Fatalf("ready after tie claim = %v, err = %v", ready, err)
		}
	})

	t.Run("descriptor_validation_and_legacy_classification", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "validation")
		key, meta := Fixture(scope, "oversized", time.Unix(10, 0).UTC())
		meta.Schema.Content = make([]byte, (4<<20)+1)
		meta.Schema.Digest = digest(meta.Schema.Content)
		meta.SchemaDigest = meta.Schema.Digest
		if _, err := harness.Store.Reserve(ctx, key, meta); !errors.Is(err, app.ErrExecutionDescriptorUnavailable) {
			t.Fatalf("oversized descriptor error = %v", err)
		}
		oversizedID := knowl.OperationID(fmt.Sprintf("%s:fixture:oversized@1#%s", scope, key.Version.Digest[:16]))
		if _, err := harness.Store.Operation(ctx, scope, oversizedID); !errors.Is(err, app.ErrOperationNotFound) {
			t.Fatalf("partial oversized operation error = %v", err)
		}

		legacyKey, _ := Fixture(scope, "legacy", time.Unix(20, 0).UTC())
		legacy, err := harness.Store.Reserve(ctx, legacyKey, knowl.OperationMeta{
			Key: legacyKey, SchemaDigest: "historical-schema", CreatedAt: time.Unix(20, 0).UTC(),
		})
		if err != nil {
			t.Fatalf("reserve legacy row: %v", err)
		}
		if _, err := harness.Store.Execution(ctx, scope, legacy.ID); !errors.Is(err, app.ErrExecutionDescriptorUnavailable) {
			t.Fatalf("legacy execution error = %v", err)
		}
		failures, err := harness.Store.DescriptorFailures(ctx, scope, 10)
		if err != nil || len(failures) != 1 || failures[0] != legacy.ID {
			t.Fatalf("descriptor failures = %v, err = %v", failures, err)
		}
		ready, err := harness.Store.ResumeReady(ctx, scope, 10)
		if err != nil || len(ready) != 0 {
			t.Fatalf("legacy ready set = %v, err = %v", ready, err)
		}
	})

	t.Run("deterministic_readiness_renew_release_and_expiry", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "leases")
		laterKey, laterMeta := Fixture(scope, "later", time.Unix(20, 0).UTC())
		later, err := harness.Store.Reserve(ctx, laterKey, laterMeta)
		if err != nil {
			t.Fatalf("reserve later work: %v", err)
		}
		earlierKey, earlierMeta := Fixture(scope, "earlier", time.Unix(10, 0).UTC())
		earlier, err := harness.Store.Reserve(ctx, earlierKey, earlierMeta)
		if err != nil {
			t.Fatalf("reserve earlier work: %v", err)
		}
		ready, err := harness.Store.ResumeReady(ctx, scope, 10)
		if err != nil || len(ready) != 2 || ready[0] != earlier.ID || ready[1] != later.ID {
			t.Fatalf("ordered ready set = %v, err = %v", ready, err)
		}

		firstLease := futureLease("worker-first")
		claim, err := harness.Store.ClaimReady(ctx, scope, firstLease)
		if err != nil || claim.Operation.ID != earlier.ID || claim.Descriptor.OperationID != earlier.ID {
			t.Fatalf("first claim = %#v, err = %v", claim, err)
		}
		if attempts := harness.WorkAttempts(t, scope, earlier.ID); attempts != 1 {
			t.Fatalf("first claim work attempts = %d, want 1", attempts)
		}
		if err := harness.Store.RenewClaim(ctx, scope, earlier.ID, "wrong-token", futureLease("wrong")); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("wrong-token renewal error = %v", err)
		}
		renewed := futureLease("worker-renewed")
		if err := harness.Store.RenewClaim(ctx, scope, earlier.ID, firstLease.Token, renewed); err != nil {
			t.Fatalf("renew claim: %v", err)
		}
		if err := harness.Store.ReleaseClaim(ctx, scope, earlier.ID, renewed.Token); err != nil {
			t.Fatalf("release claim: %v", err)
		}
		claim, err = harness.Store.ClaimReady(ctx, scope, futureLease("expiry-owner"))
		if err != nil {
			t.Fatalf("claim expiry fixture = %#v, err = %v", claim, err)
		}
		expiringID := claim.Operation.ID
		harness.Expire(t, scope, expiringID)
		reclaimed, err := harness.Store.ClaimReady(ctx, scope, futureLease("reclaimer"))
		if err != nil || reclaimed.Operation.ID != expiringID {
			t.Fatalf("reclaimed work = %#v, err = %v", reclaimed, err)
		}
		if reclaimed.Lease.Token == claim.Lease.Token {
			t.Fatalf("reclaim reused work lease token %q", reclaimed.Lease.Token)
		}
		if attempts := harness.WorkAttempts(t, scope, expiringID); attempts != 2 {
			t.Fatalf("reclaimed work attempts = %d, want 2", attempts)
		}
	})

	t.Run("durable_delayed_retry_ownership_counters_and_commit_cleanup", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "retry")
		key, meta := Fixture(scope, "transient", time.Unix(10, 0).UTC())
		reserved, err := harness.Store.Reserve(ctx, key, meta)
		if err != nil {
			t.Fatalf("reserve retry work: %v", err)
		}
		firstLease := futureLease("retry-owner-1")
		claim, err := harness.Store.ClaimOperation(ctx, scope, reserved.ID, firstLease)
		if err != nil {
			t.Fatalf("claim retry work: %v", err)
		}
		if claim.Operation.WorkAttempt != 1 || claim.Operation.RetryAttempt != 1 {
			t.Fatalf("first retry counters = work %d cycle %d, want 1/1", claim.Operation.WorkAttempt, claim.Operation.RetryAttempt)
		}
		failure := knowl.Failure{Class: testProviderFailureClass, Reason: testProviderFailureReason, OperationID: string(reserved.ID)}
		readyAt := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
		if err := harness.Store.ScheduleRetry(ctx, scope, reserved.ID, "wrong-owner", failure, readyAt); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("wrong-owner retry scheduling error = %v", err)
		}
		unsafe := failure
		unsafe.Reason = testUnsafeFailureReason
		if err := harness.Store.ScheduleRetry(ctx, scope, reserved.ID, firstLease.Token, unsafe, readyAt); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("unsafe retry scheduling error = %v", err)
		}
		if err := harness.Store.ScheduleRetry(ctx, scope, reserved.ID, firstLease.Token, failure, readyAt); err != nil {
			t.Fatalf("schedule delayed retry: %v", err)
		}

		peer := harness.OpenPeer(t)
		delayed, err := peer.Operation(ctx, scope, reserved.ID)
		if err != nil {
			t.Fatalf("read delayed retry from peer: %v", err)
		}
		if delayed.Status == knowl.StatusFailed || delayed.WorkAttempt != 1 || delayed.RetryAttempt != 1 ||
			delayed.Failure == nil || delayed.Failure.Class != failure.Class || delayed.Failure.Reason != failure.Reason ||
			!delayed.ReadyAt.Equal(readyAt) {
			t.Fatalf("durable delayed retry = %#v", delayed)
		}
		if ready, err := peer.ResumeReady(ctx, scope, 10); err != nil || len(ready) != 0 {
			t.Fatalf("future retry ready set = %v, err = %v", ready, err)
		}
		if _, err := peer.ClaimOperation(ctx, scope, reserved.ID, futureLease("too-early")); !errors.Is(err, app.ErrNoReadyOperation) {
			t.Fatalf("future targeted claim error = %v", err)
		}

		harness.ReadyNow(t, scope, reserved.ID)
		secondLease := futureLease("retry-owner-2")
		claim, err = peer.ClaimOperation(ctx, scope, reserved.ID, secondLease)
		if err != nil {
			t.Fatalf("claim retry after deadline: %v", err)
		}
		if claim.Operation.WorkAttempt != 2 || claim.Operation.RetryAttempt != 2 {
			t.Fatalf("second retry counters = work %d cycle %d, want 2/2", claim.Operation.WorkAttempt, claim.Operation.RetryAttempt)
		}
		if err := peer.SavePlan(ctx, reserved.ID, knowl.PlanSummary{OperationID: string(reserved.ID), Digest: strings.Repeat("c", 64)}); err != nil {
			t.Fatalf("save retry plan: %v", err)
		}
		if err := peer.MarkApplying(ctx, reserved.ID, knowl.Lease{Token: "apply-owner", ExpiresAt: time.Now().UTC().Add(time.Minute)}); err != nil {
			t.Fatalf("mark retry applying: %v", err)
		}
		if err := peer.CommitOutcome(ctx, reserved.ID, knowl.ContentCommit{OperationID: string(reserved.ID), Generation: "retry-generation"}); err != nil {
			t.Fatalf("commit retry: %v", err)
		}
		if err := peer.ScheduleRetry(ctx, scope, reserved.ID, secondLease.Token, failure, time.Now().UTC().Add(time.Hour)); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("committed retry scheduling error = %v", err)
		}
		committed, err := harness.Store.Operation(ctx, scope, reserved.ID)
		if err != nil || committed.Status != knowl.StatusCommitted || committed.Failure != nil || committed.WorkAttempt != 2 || committed.RetryAttempt != 2 {
			t.Fatalf("committed retry operation = %#v, err = %v", committed, err)
		}

		expiredKey, expiredMeta := Fixture(scope, "expired-scheduler", time.Unix(20, 0).UTC())
		expired, err := harness.Store.Reserve(ctx, expiredKey, expiredMeta)
		if err != nil {
			t.Fatalf("reserve expired scheduler work: %v", err)
		}
		expiredLease := futureLease("expired-scheduler")
		if _, err := harness.Store.ClaimOperation(ctx, scope, expired.ID, expiredLease); err != nil {
			t.Fatalf("claim expired scheduler work: %v", err)
		}
		harness.Expire(t, scope, expired.ID)
		if err := harness.Store.ScheduleRetry(ctx, scope, expired.ID, expiredLease.Token, failure, time.Now().UTC().Add(time.Hour)); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("expired-owner retry scheduling error = %v", err)
		}
		if err := harness.Store.FailClaim(ctx, scope, expired.ID, expiredLease.Token, failure); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("expired-owner terminal failure error = %v", err)
		}
		reclaimed, err := harness.Store.ClaimOperation(ctx, scope, expired.ID, futureLease("terminal-owner"))
		if err != nil {
			t.Fatalf("reclaim terminal failure work: %v", err)
		}
		if err := harness.Store.FailClaim(ctx, scope, expired.ID, reclaimed.Lease.Token, failure); err != nil {
			t.Fatalf("record owned terminal failure: %v", err)
		}
		terminal, err := harness.Store.Operation(ctx, scope, expired.ID)
		if err != nil || terminal.Status != knowl.StatusFailed || terminal.Failure == nil || terminal.Failure.Reason != failure.Reason {
			t.Fatalf("owned terminal failure = %#v, err = %v", terminal, err)
		}
	})

	t.Run("two_active_claims_renew_and_expire_independently", func(t *testing.T) {
		ctx := t.Context()
		scope := childScope(harness.Scope, "two-workers")
		for _, id := range []string{"first", "second"} {
			key, meta := Fixture(scope, id, time.Unix(10, 0))
			if _, err := harness.Store.Reserve(ctx, key, meta); err != nil {
				t.Fatal(err)
			}
		}
		peer := harness.OpenPeer(t)
		first, err := harness.Store.ClaimReady(ctx, scope, futureLease("two-first"))
		if err != nil {
			t.Fatal(err)
		}
		second, err := peer.ClaimReady(ctx, scope, futureLease("two-second"))
		if err != nil {
			t.Fatal(err)
		}
		if first.Operation.ID == second.Operation.ID || first.Lease.Token == second.Lease.Token {
			t.Fatal("owners overlap")
		}
		if _, err = peer.ClaimReady(ctx, scope, futureLease("third")); !errors.Is(err, app.ErrNoReadyOperation) {
			t.Fatalf("duplicate admission=%v", err)
		}
		if err = peer.RenewClaim(ctx, scope, first.Operation.ID, second.Lease.Token, futureLease("cross-owner")); !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("cross owner renewal=%v", err)
		}
		if err = harness.Store.RenewClaim(ctx, scope, first.Operation.ID, first.Lease.Token, futureLease("two-first-renewed")); err != nil {
			t.Fatal(err)
		}
		if err = peer.RenewClaim(ctx, scope, second.Operation.ID, second.Lease.Token, futureLease("two-second-renewed")); err != nil {
			t.Fatal(err)
		}
		harness.Expire(t, scope, first.Operation.ID)
		reclaimed, err := peer.ClaimReady(ctx, scope, futureLease("two-recovered"))
		if err != nil || reclaimed.Operation.ID != first.Operation.ID || reclaimed.Operation.WorkAttempt != 2 {
			t.Fatalf("recovery=%#v %v", reclaimed, err)
		}
		if err = peer.RenewClaim(ctx, scope, second.Operation.ID, "two-second-renewed", futureLease("two-second-still-owned")); err != nil {
			t.Fatalf("sibling ownership lost=%v", err)
		}
		if harness.WorkAttempts(t, scope, second.Operation.ID) != 1 {
			t.Fatal("sibling attempt changed")
		}
	})

	t.Run("concurrent_exclusion_scope_and_terminal_filtering", func(t *testing.T) {
		ctx := context.Background()
		scope := childScope(harness.Scope, "concurrency")
		key, meta := Fixture(scope, "exclusive", time.Unix(10, 0).UTC())
		reserved, err := harness.Store.Reserve(ctx, key, meta)
		if err != nil {
			t.Fatalf("reserve exclusive work: %v", err)
		}
		stores := []app.OperationStore{harness.OpenPeer(t), harness.OpenPeer(t)}
		start := make(chan struct{})
		results := make(chan claimResult, len(stores))
		var wait sync.WaitGroup
		for index, store := range stores {
			wait.Add(1)
			go func(index int, store app.OperationStore) {
				defer wait.Done()
				<-start
				claim, claimErr := store.ClaimReady(ctx, scope, futureLease(fmt.Sprintf("concurrent-%d", index)))
				results <- claimResult{claim: claim, err: claimErr}
			}(index, store)
		}
		close(start)
		wait.Wait()
		close(results)
		var success, empty int
		var owner string
		for result := range results {
			switch {
			case result.err == nil:
				success++
				owner = result.claim.Lease.Token
				if result.claim.Operation.ID != reserved.ID {
					t.Fatalf("claimed %q, want %q", result.claim.Operation.ID, reserved.ID)
				}
			case errors.Is(result.err, app.ErrNoReadyOperation):
				empty++
			default:
				t.Fatalf("concurrent claim error = %v", result.err)
			}
		}
		if success != 1 || empty != 1 {
			t.Fatalf("concurrent claims: success=%d empty=%d", success, empty)
		}
		if err := harness.Store.ReleaseClaim(ctx, scope, reserved.ID, owner); err != nil {
			t.Fatalf("release concurrent owner: %v", err)
		}
		if err := harness.Store.Fail(ctx, reserved.ID, knowl.Failure{Class: testFixtureValue, OperationID: string(reserved.ID)}); err != nil {
			t.Fatalf("mark terminal: %v", err)
		}
		ready, err := harness.Store.ResumeReady(ctx, scope, 10)
		if err != nil || len(ready) != 0 {
			t.Fatalf("terminal ready set = %v, err = %v", ready, err)
		}

		otherScope := childScope(harness.Scope, "other")
		otherKey, otherMeta := Fixture(otherScope, "exclusive", time.Unix(10, 0).UTC())
		other, err := harness.Store.Reserve(ctx, otherKey, otherMeta)
		if err != nil {
			t.Fatalf("reserve other scope: %v", err)
		}
		if other.ID == reserved.ID {
			t.Fatalf("scope-bound operation IDs collided: %q", other.ID)
		}
		if _, err := harness.Store.Operation(ctx, otherScope, reserved.ID); !errors.Is(err, app.ErrOperationNotFound) {
			t.Fatalf("cross-scope operation read error = %v", err)
		}
		if _, err := harness.Store.Operation(ctx, scope, other.ID); !errors.Is(err, app.ErrOperationNotFound) {
			t.Fatalf("reverse cross-scope operation read error = %v", err)
		}
		otherReady, err := harness.Store.ResumeReady(ctx, otherScope, 10)
		if err != nil || len(otherReady) != 1 || otherReady[0] != other.ID {
			t.Fatalf("other-scope ready set = %v, err = %v", otherReady, err)
		}
		if ready, err := harness.Store.ResumeReady(ctx, scope, 10); err != nil || len(ready) != 0 {
			t.Fatalf("scope isolation ready set = %v, err = %v", ready, err)
		}
		if _, err := harness.Store.Execution(ctx, otherScope, reserved.ID); !errors.Is(err, app.ErrOperationNotFound) {
			t.Fatalf("cross-scope descriptor error = %v", err)
		}
	})
}

type claimResult struct {
	claim knowl.WorkClaim
	err   error
}

// Fixture returns one valid bounded durable execution descriptor.
func Fixture(scope knowl.ScopeRef, id string, createdAt time.Time) (knowl.OperationKey, knowl.OperationMeta) {
	schema := []byte("# Schema\n\nversion: 1\n")
	schemaDigest := digest(schema)
	key := knowl.OperationKey{
		Scope:   scope,
		Source:  knowl.SourceRef{Adapter: testFixtureValue, ID: id},
		Version: knowl.SourceVersion{Version: "1", Digest: strings.Repeat("a", 64)},
	}
	return key, knowl.OperationMeta{
		Key: key,
		AcceptedSource: knowl.AcceptedSource{
			Scope: scope, Source: key.Source, Version: key.Version,
			MediaType: testMarkdownMediaType,
			SourceDocument: knowl.SourceDocument{
				SourceID: operatorConfiguredSourceID, DocumentID: knowl.DocumentID(id + ".md"), Revision: "1",
				URI: "file:///srv/wiki/" + id + ".md",
			},
			ManifestRef: "raw/source/version/manifest.yaml",
		},
		Schema:       knowl.SchemaDocument{Scope: scope, Digest: schemaDigest, Version: "1", Content: schema},
		SchemaDigest: schemaDigest,
		CreatedAt:    createdAt,
	}
}

func childScope(parent knowl.ScopeRef, suffix string) knowl.ScopeRef {
	return knowl.ScopeRef(fmt.Sprintf("%s_%s", parent, suffix))
}

func futureLease(token string) knowl.WorkLease {
	return knowl.WorkLease{Token: token, ExpiresAt: time.Now().UTC().Add(10 * time.Minute)}
}

func digest(content []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(content))
}

// CheckPriorityMigration verifies an existing lease and queue state survive the upgrade.
func CheckPriorityMigration(t *testing.T, db *sql.DB, store app.OperationStore, upgrade func()) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `INSERT INTO knowl_operations
 (operation_id,scope,source_adapter,source_id,source_version,source_digest,schema_digest,status,work_attempt,work_lease_token,created_at,updated_at,work_ready_at)
 VALUES ('old-job','legacy','fixture','doc','v1','digest','schema','received',3,'existing-lease',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	key, meta := Fixture("legacy-queue", "work-before-migration", time.Unix(1, 0).UTC())
	oldID := InsertLegacyReservation(t, db, key, meta, meta.CreatedAt.Format(time.RFC3339Nano))
	upgrade()
	meta.Priority = knowl.SourcePriorityHigh
	replay, err := store.Reserve(t.Context(), key, meta)
	if err != nil || replay.New || replay.ID != oldID {
		t.Fatalf("legacy replay=%q err=%v", replay.ID, err)
	}
	key, meta = Fixture("legacy-queue", "new-work", time.Unix(2, 0))
	meta.Priority = knowl.SourcePriorityHigh
	newJob, err := store.Reserve(t.Context(), key, meta)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []knowl.OperationID{newJob.ID, oldID} {
		claim, err := store.ClaimReady(t.Context(), key.Scope, futureLease("legacy-"+string(want)))
		if err != nil || claim.Operation.ID != want {
			t.Fatalf("legacy queue claim=%q want=%q err=%v", claim.Operation.ID, want, err)
		}
	}

	var priority, attempts int
	var status, lease string
	err = db.QueryRowContext(t.Context(), `SELECT work_priority,work_attempt,status,work_lease_token FROM knowl_operations WHERE operation_id='old-job'`).Scan(&priority, &attempts, &status, &lease)
	if err != nil || priority != 0 || attempts != 3 || status != "received" || lease != "existing-lease" {
		t.Fatalf("migrated operation priority=%d attempts=%d status=%q lease=%q error=%v", priority, attempts, status, lease, err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE knowl_operations SET work_priority=2 WHERE operation_id='old-job'`); err == nil {
		t.Fatal("out-of-range priority accepted")
	}
}

// InsertLegacyReservation writes a source operation using the pre-priority schema.
func InsertLegacyReservation(t *testing.T, db *sql.DB, key knowl.OperationKey, meta knowl.OperationMeta, timestamp any) knowl.OperationID {
	t.Helper()
	id, err := app.SourceOperationID(key)
	if err != nil {
		t.Fatal(err)
	}
	doc := ""
	if meta.AcceptedSource.SourceDocument != (knowl.SourceDocument{}) {
		encoded, err := json.Marshal(meta.AcceptedSource.SourceDocument)
		if err != nil {
			t.Fatal(err)
		}
		doc = string(encoded)
	}
	_, err = db.ExecContext(t.Context(), `INSERT INTO knowl_operations(operation_id,scope,source_adapter,source_id,source_version,source_digest,schema_digest,status,created_at,updated_at,work_ready_at,accepted_media_type,source_manifest_ref,accepted_source_document,schema_version,schema_snapshot) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$9,$10,$11,$12,$13,$14)`, id, key.Scope, key.Source.Adapter, key.Source.ID, key.Version.Version, key.Version.Digest, meta.SchemaDigest, knowl.StatusReceived, timestamp, meta.AcceptedSource.MediaType, meta.AcceptedSource.ManifestRef, doc, meta.Schema.Version, meta.Schema.Content)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
