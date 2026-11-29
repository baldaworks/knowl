package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestMaintenancePolicyProjectionVersions(t *testing.T) {
	legacy := MaintenanceRetrievalPolicy{Mode: knowl.RetrievalHybrid, ModelSpace: strings.Repeat("a", 64), Preprocessing: "old", VectorNormalization: "unit", Fusion: "rrf", RankConstant: 60, MinimumCandidates: 20, MaximumCandidates: 100, CandidateMultiplier: 4, MaxChunks: 8192, MaxProjectionBytes: 64 << 20, FailurePolicy: EmbeddingStrict}
	modern := legacy
	modern.Projection = IncrementalProjection
	modern.MaxChunks, modern.MaxProjectionBytes = 0, 0
	for _, p := range []MaintenanceRetrievalPolicy{legacy, modern} {
		payload, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var restored MaintenanceRetrievalPolicy
		if err = json.Unmarshal(payload, &restored); err != nil || restored != p {
			t.Fatalf("round trip=%v err=%v", restored, err)
		}
		if err = validateMaintenanceRetrievalPolicy(&restored); err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(payload, &fields); err != nil {
			t.Fatal(err)
		}
		_, hasLimit := fields["max_projection_bytes"]
		_, hasProjection := fields["projection"]
		if hasLimit != (p.Projection == "") || hasProjection == hasLimit {
			t.Fatalf("projection descriptor fields %v", fields)
		}
	}
	legacy.Projection = IncrementalProjection
	if err := validateMaintenanceRetrievalPolicy(&legacy); !errors.Is(err, ErrExecutionDescriptorUnavailable) {
		t.Fatalf("contradictory descriptor: %v", err)
	}
}
