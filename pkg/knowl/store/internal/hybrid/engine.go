package hybrid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

const FusionRankConstant = 60

// Engine is immutable for one store lifetime. It owns no SQL transactions.
type Engine struct {
	WakeProjection  func(knowl.ScopeRef)
	RetryProjection func(knowl.ScopeRef)
	Provider        app.EmbeddingProvider
	Space           app.EmbeddingSpace
	Fingerprint     string
	FailurePolicy   app.EmbeddingFailurePolicy
	rebuildTimeout  time.Duration
}

func New(options []app.EmbeddingOptions) (*Engine, error) {
	if len(options) == 0 {
		return nil, nil
	}
	if len(options) != 1 {
		return nil, failure(knowl.RetrievalInvalidConfiguration)
	}
	option := options[0]
	if option.Provider == nil {
		if option.Space != (app.EmbeddingSpace{}) || option.FailurePolicy != "" || option.RebuildTimeout != 0 {
			return nil, failure(knowl.RetrievalInvalidConfiguration)
		}
		return nil, nil
	}
	if option.RebuildTimeout < 0 {
		return nil, failure(knowl.RetrievalInvalidConfiguration)
	}
	space, err := app.NormalizeEmbeddingSpace(option.Space)
	if err != nil {
		return nil, err
	}
	policy := option.FailurePolicy
	if policy == "" {
		policy = app.EmbeddingFallbackLexical
	}
	if policy != app.EmbeddingFallbackLexical && policy != app.EmbeddingStrict {
		return nil, failure(knowl.RetrievalInvalidConfiguration)
	}
	hash, err := SpaceFingerprint(space)
	if err != nil {
		return nil, err
	}
	return &Engine{WakeProjection: option.WakeProjection, RetryProjection: option.RetryProjection, Provider: option.Provider, Space: space, Fingerprint: hash, FailurePolicy: policy, rebuildTimeout: option.RebuildTimeout}, nil
}

// RebuildTimeout returns the complete-build budget, including for an inert engine.
func (engine *Engine) RebuildTimeout() time.Duration {
	if engine == nil || engine.rebuildTimeout == 0 {
		return app.DefaultProjectionRebuildTimeout
	}
	return engine.rebuildTimeout
}

// Build stages complete bounded vectors outside all SQL locks. Its caller first
// commits the lexical snapshot and later publishes this result by snapshot CAS.
func (engine *Engine) Build(ctx context.Context, snapshot knowl.WorkspaceSnapshot, digest string) (ProjectionState, []Chunk, error) {
	return engine.build(ctx, snapshot, digest, nil)
}

// BuildWithReuse accepts only a complete prior projection in the current model
// space whose chunk hashes match the prior lexical pages. Invalid prior state
// falls back to full inference. The caller must read prior pages, state and
// chunks in one consistent transaction and verify their snapshot identity.
func (engine *Engine) BuildWithReuse(ctx context.Context, snapshot knowl.WorkspaceSnapshot, digest string, previous *ProjectionState, previousChunks []Chunk, previousPages []knowl.PageSnapshot) (ProjectionState, []Chunk, error) {
	var reusable map[knowl.PageID]map[string][]float32
	if previous != nil && previous.Space == engine.Fingerprint && previous.Dimensions == engine.Space.Dimensions && previous.Mode == knowl.RetrievalHybrid && ValidateProjection(ctx, *previous, previousChunks) == nil && engine.authenticatedPrevious(ctx, *previous, previousChunks, previousPages) {
		reusable = make(map[knowl.PageID]map[string][]float32)
		for _, chunk := range previousChunks {
			if reusable[chunk.PageID] == nil {
				reusable[chunk.PageID] = make(map[string][]float32)
			}
			reusable[chunk.PageID][chunk.ContentHash] = chunk.Vector
		}
	}
	return engine.build(ctx, snapshot, digest, reusable)
}

func (engine *Engine) authenticatedPrevious(ctx context.Context, state ProjectionState, chunks []Chunk, pages []knowl.PageSnapshot) bool {
	coverage, err := DecodeCoverage(state.Coverage)
	if err != nil {
		return false
	}
	expected := make(map[knowl.PageID]PageCoverage, len(coverage))
	for _, page := range coverage {
		expected[page.PageID] = page
	}
	inputHashes := make(map[knowl.PageID][]string, len(coverage))
	for _, page := range pages {
		if err := ctx.Err(); err != nil {
			return false
		}
		if !projectionmeta.SemanticPage(page) {
			continue
		}
		manifest, found := expected[page.ID]
		if !found || manifest.PageDigest != page.Digest {
			return false
		}
		if _, duplicate := inputHashes[page.ID]; duplicate {
			return false
		}
		prepared, err := PreparePage(ctx, page, engine.Space)
		if err != nil || len(prepared.Inputs) != manifest.Chunks {
			return false
		}
		hashes := make([]string, len(prepared.Inputs))
		for i, input := range prepared.Inputs {
			hash := sha256.Sum256([]byte(input))
			hashes[i] = hex.EncodeToString(hash[:])
		}
		inputHashes[page.ID] = hashes
	}
	if len(inputHashes) != len(coverage) {
		return false
	}
	for _, chunk := range chunks {
		if chunk.ContentHash != inputHashes[chunk.PageID][chunk.Ordinal] {
			return false
		}
	}
	return true
}

func (engine *Engine) build(ctx context.Context, snapshot knowl.WorkspaceSnapshot, digest string, reusable map[knowl.PageID]map[string][]float32) (ProjectionState, []Chunk, error) {
	state := ProjectionState{Space: engine.Fingerprint, SnapshotDigest: digest, Dimensions: engine.Space.Dimensions, Mode: knowl.RetrievalHybrid, ReadyAt: time.Now().UTC()}
	buildCtx, cancel := context.WithTimeout(ctx, engine.RebuildTimeout())
	defer cancel()
	pages := append([]knowl.PageSnapshot(nil), snapshot.Pages...)
	sort.Slice(pages, func(i, j int) bool { return pages[i].ID < pages[j].ID })
	preparedPages := make([]PreparedText, len(pages))
	coverage := make([]PageCoverage, 0, len(pages))
	chunks := make([]Chunk, 0)
	bytes := 256
	totalChunks := 0
	for i, page := range pages {
		prepared, err := PreparePage(buildCtx, page, engine.Space)
		if err != nil {
			return state, nil, err
		}
		if totalChunks+len(prepared.Inputs) > MaxChunks {
			return state, nil, failure(knowl.RetrievalProjectionCapacity)
		}
		totalChunks += len(prepared.Inputs)
		bytes += len(prepared.Inputs) * (len(page.ID) + len(page.Digest) + 64 + len(engine.Fingerprint) + 32 + engine.Space.Dimensions*4)
		if bytes > MaxProjectionBytes {
			return state, nil, failure(knowl.RetrievalProjectionCapacity)
		}
		preparedPages[i] = prepared
		if projectionmeta.SemanticPage(page) {
			coverage = append(coverage, PageCoverage{PageID: page.ID, PageDigest: page.Digest, Chunks: len(prepared.Inputs)})
		}
	}
	encodedCoverage, err := EncodeCoverage(coverage)
	if err != nil {
		return state, nil, failure(knowl.RetrievalInvalidInput)
	}
	state.Coverage = encodedCoverage
	if bytes+len(state.Coverage) > MaxProjectionBytes || len(state.Coverage) > MaxCoverageBytes || len(coverage) > MaxChunks {
		return state, nil, failure(knowl.RetrievalProjectionCapacity)
	}
	for i, page := range pages {
		prepared := preparedPages[i]
		if len(prepared.Inputs) == 0 {
			continue
		}
		pendingInputs := make([]string, 0, EmbeddingBatchChunks)
		pendingOrdinals := make([]int, 0, EmbeddingBatchChunks)
		pageChunks := make([]Chunk, len(prepared.Inputs))
		flush := func() error {
			if len(pendingInputs) == 0 {
				return nil
			}
			vectors, err := engine.Provider.Embed(buildCtx, pendingInputs)
			if err != nil {
				return err
			}
			if len(vectors) != len(pendingInputs) {
				return failure(knowl.RetrievalInvalidResponse)
			}
			for i, ordinal := range pendingOrdinals {
				if err := ValidateVector(vectors[i], engine.Space.Dimensions); err != nil {
					return err
				}
				pageChunks[ordinal].Vector = vectors[i]
			}
			pendingInputs = pendingInputs[:0]
			pendingOrdinals = pendingOrdinals[:0]
			return nil
		}
		for ordinal, input := range prepared.Inputs {
			if err := buildCtx.Err(); err != nil {
				return state, nil, err
			}
			hash := sha256.Sum256([]byte(input))
			contentHash := hex.EncodeToString(hash[:])
			pageChunks[ordinal] = Chunk{PageID: page.ID, PageDigest: page.Digest, Ordinal: ordinal, ContentHash: contentHash}
			if vector, found := reusable[page.ID][contentHash]; found {
				pageChunks[ordinal].Vector = append([]float32(nil), vector...)
				continue
			}
			pendingInputs = append(pendingInputs, input)
			pendingOrdinals = append(pendingOrdinals, ordinal)
			if len(pendingInputs) == EmbeddingBatchChunks {
				if err := flush(); err != nil {
					return state, nil, err
				}
			}
		}
		if err := flush(); err != nil {
			return state, nil, err
		}
		chunks = append(chunks, pageChunks...)
	}
	state.ChunkCount = len(chunks)
	if err := ctx.Err(); err != nil {
		return state, nil, err
	}
	if err := ValidateProjection(buildCtx, state, chunks); err != nil {
		return state, nil, err
	}
	return state, chunks, nil
}

func (engine *Engine) Report() knowl.RetrievalReport {
	if engine == nil {
		return knowl.RetrievalReport{Requested: knowl.RetrievalLexical, Effective: knowl.RetrievalLexical}
	}
	return knowl.RetrievalReport{Requested: knowl.RetrievalHybrid, Effective: knowl.RetrievalHybrid, ModelSpace: engine.Fingerprint[:16]}
}

// Failure returns a safe per-call failure/degradation, preserving cancellation
// and invalid caller/configuration errors instead of masking them as success.
func (engine *Engine) Failure(ctx context.Context, report knowl.RetrievalReport, cause error) (knowl.RetrievalReport, error) {
	report.Effective = knowl.RetrievalFailed
	if err := ctx.Err(); err != nil {
		report.Reason = knowl.RetrievalDeadline
		return report, err
	}
	report.Reason = knowl.RetrievalUnavailable
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) {
		report.Reason = knowl.RetrievalDeadline
	}
	var classified *app.EmbeddingError
	if errors.As(cause, &classified) && app.ValidRetrievalFailure(classified.Code) {
		report.Reason = classified.Code
	}
	if engine.FailurePolicy == app.EmbeddingFallbackLexical && report.Reason != knowl.RetrievalInvalidInput && report.Reason != knowl.RetrievalInvalidConfiguration {
		report.Effective = knowl.RetrievalDegraded
		return report, nil
	}
	return report, failure(report.Reason)
}

func CandidateLimit(limit int) int { return min(100, max(20, 4*limit)) }

// Fuse preserves channel rank positions, deduplicates pages per channel and
// uses page identity for equal reciprocal-rank scores.
func Fuse(lexical, dense []knowl.PageID, limit int) []knowl.PageID {
	scores := make(map[knowl.PageID]float64, len(lexical)+len(dense))
	for _, channel := range [][]knowl.PageID{lexical, dense} {
		seen := make(map[knowl.PageID]bool, len(channel))
		for rank, id := range channel {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			scores[id] += 1 / float64(FusionRankConstant+rank+1)
		}
	}
	ids := make([]knowl.PageID, 0, len(scores))
	for id := range scores {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if scores[ids[i]] != scores[ids[j]] {
			return scores[ids[i]] > scores[ids[j]]
		}
		return ids[i] < ids[j]
	})
	return ids[:min(limit, len(ids))]
}

func (engine *Engine) EmbedQuery(ctx context.Context, prepared PreparedText) ([][]float32, error) {
	if len(prepared.Inputs) == 0 || len(prepared.Inputs) > QueryChunks {
		return nil, failure(knowl.RetrievalInvalidInput)
	}
	vectors, err := engine.Provider.Embed(ctx, prepared.Inputs)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	if err != nil {
		return nil, err
	}
	if len(vectors) != len(prepared.Inputs) {
		return nil, failure(knowl.RetrievalInvalidResponse)
	}
	for _, vector := range vectors {
		if err := ValidateVector(vector, engine.Space.Dimensions); err != nil {
			return nil, err
		}
	}
	return vectors, nil
}

func (engine *Engine) MaintenancePolicy() *app.MaintenanceRetrievalPolicy {
	if engine == nil {
		return nil
	}
	return &app.MaintenanceRetrievalPolicy{Mode: knowl.RetrievalHybrid, ModelSpace: engine.Fingerprint, Preprocessing: PreprocessingVersion, VectorNormalization: "unit-float32-v1", Fusion: "page-max-native-cosine-rrf-v2", RankConstant: FusionRankConstant, MinimumCandidates: 20, MaximumCandidates: 100, CandidateMultiplier: 4, Projection: app.IncrementalProjection, FailurePolicy: engine.FailurePolicy}
}
