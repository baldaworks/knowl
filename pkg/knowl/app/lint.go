package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/okf"
	"github.com/baldaworks/knowl/pkg/knowl/types"
	knowlwiki "github.com/baldaworks/knowl/pkg/knowl/wiki"
)

const (
	lintError             = "error"
	lintWarning           = "warning"
	lintInfo              = "info"
	rootCatalogBundlePath = "index.md"
)

// LintOptions configures deterministic lint and optional suggestion-only model lint.
type LintOptions struct {
	ReadLimits knowl.ReadLimits
	Maintainer Maintainer
}

// LintService inspects canonical workspace metadata without mutating it.
type LintService struct {
	content    ContentStore
	index      SearchIndex
	maintainer Maintainer
	limits     knowl.ReadLimits
}

type projectionChecker interface {
	CheckProjection(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error
}

// NewLintService constructs a deterministic lint service.
func NewLintService(content ContentStore, index SearchIndex, options LintOptions) (*LintService, error) {
	if content == nil || index == nil {
		return nil, fmt.Errorf("lint dependencies are required")
	}
	limits, err := normalizeReadLimits(options.ReadLimits)
	if err != nil {
		return nil, err
	}
	return &LintService{content: content, index: index, maintainer: options.Maintainer, limits: limits}, nil
}

// Lint returns deterministic structural, provenance, index, log, and projection findings.
func (service *LintService) Lint(ctx context.Context, scope knowl.ScopeRef) (knowl.LintReport, error) {
	ctx = nonNilContext(ctx)
	if strings.TrimSpace(string(scope)) == "" {
		return knowl.LintReport{}, ErrQueryInvalid
	}
	readCtx, cancel := boundedReadContext(ctx, service.limits)
	defer cancel()
	inspection, err := service.content.Inspect(readCtx, scope)
	if err != nil {
		return knowl.LintReport{}, fmt.Errorf("inspect workspace for lint: %w", err)
	}
	findings := make([]knowl.LintFinding, 0)
	findings = append(findings, lintRawSources(inspection.RawSources)...)
	findings = append(findings, lintPages(inspection.Snapshot, inspection.Index, inspection.Catalogs, inspection.RawSources)...)
	findings = append(findings, lintLog(inspection)...)
	if checker, ok := service.index.(projectionChecker); ok {
		if err := checker.CheckProjection(readCtx, inspection.Snapshot); err != nil {
			findings = append(findings, knowl.LintFinding{Code: "projection.drift", Severity: lintError, Message: "SQL/search projection is not ready or does not match canonical Markdown"})
		}
	} else {
		findings = append(findings, knowl.LintFinding{Code: "projection.unavailable", Severity: lintInfo, Message: "configured search index does not expose projection drift checks"})
	}
	if service.maintainer != nil {
		findings = append(findings, service.suggestions(readCtx, inspection, findings)...)
	}
	sortLintFindings(findings)
	return knowl.LintReport{Scope: scope, Findings: findings, CheckedAt: time.Now().UTC()}, nil
}

func lintRawSources(records []knowl.RawSourceRecord) []knowl.LintFinding {
	findings := make([]knowl.LintFinding, 0)
	seen := make(map[string]string)
	for _, record := range records {
		if !record.Valid {
			code := "raw.manifest_invalid"
			if record.ErrorClass != "" {
				code = "raw." + record.ErrorClass
			}
			findings = append(findings, knowl.LintFinding{Code: code, Severity: lintError, Path: record.Path, Message: "raw source manifest or immutable content is invalid"})
			continue
		}
		key := SourceRefKey(record.Source)
		if previous, exists := seen[key]; exists && previous != record.Source.Version.Digest {
			findings = append(findings, knowl.LintFinding{Code: "raw.duplicate_identity", Severity: lintError, Path: record.Path, Message: "one source identity/version has conflicting digests"})
		}
		seen[key] = record.Source.Version.Digest
	}
	return findings
}

func lintPages(snapshot knowl.WorkspaceSnapshot, index knowl.PageSnapshot, catalogs []knowl.PageSnapshot, records []knowl.RawSourceRecord) []knowl.LintFinding {
	findings := make([]knowl.LintFinding, 0)
	pageIDs := make(map[knowl.PageID]struct{}, len(snapshot.Pages))
	pagePaths := make(map[string]knowl.PageID, len(snapshot.Pages))
	incoming := make(map[knowl.PageID]struct{})
	rawKeys := make(map[string]struct{})
	for _, record := range records {
		if record.Valid {
			rawKeys[SourceRefKey(record.Source)] = struct{}{}
		}
	}
	for _, page := range snapshot.Pages {
		if _, exists := pageIDs[page.ID]; exists {
			findings = append(findings, knowl.LintFinding{Code: "page.duplicate_id", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "multiple canonical pages use the same page ID"})
		}
		pageIDs[page.ID] = struct{}{}
		pagePaths[strings.TrimPrefix(page.Path, "wiki/")] = page.ID
		metadata, err := knowlwiki.ParseFrontmatter(page.Content)
		if err != nil {
			findings = append(findings, knowl.LintFinding{Code: "frontmatter.malformed", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page frontmatter is missing or malformed"})
		} else {
			if metadata.ID == "" {
				findings = append(findings, knowl.LintFinding{Code: "frontmatter.id_missing", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page frontmatter must declare id"})
			} else if metadata.ID != string(page.ID) {
				findings = append(findings, knowl.LintFinding{Code: "frontmatter.id_mismatch", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "frontmatter id does not match the canonical page ID"})
			}
			if metadata.Title == "" {
				findings = append(findings, knowl.LintFinding{Code: "frontmatter.title_missing", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page frontmatter must declare title"})
			}
			if metadata.Type == "" {
				findings = append(findings, knowl.LintFinding{Code: "frontmatter.type_missing", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page frontmatter must declare type"})
			}
			if len(metadata.SourceRefs) == 0 {
				findings = append(findings, knowl.LintFinding{Code: "citation.missing", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page must cite at least one accepted raw source"})
			}
			for _, sourceRef := range metadata.SourceRefs {
				if _, exists := rawKeys[sourceRef]; !exists {
					findings = append(findings, knowl.LintFinding{Code: knowl.DiagnosticCitationUnknownSource, Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page cites a raw source that is not present in the workspace", SourceRefs: []string{sourceRef}})
				}
			}
		}
		targets, malformed := knowlwiki.MarkdownTargets(page.Content)
		if malformed {
			findings = append(findings, knowl.LintFinding{Code: "link.malformed", Severity: lintError, Path: page.Path, PageID: page.ID, Message: "page contains an unterminated wiki link"})
		}
		for _, target := range targets {
			if target != "" {
				incoming[knowl.PageID(target)] = struct{}{}
			}
		}
	}
	if len(catalogs) == 0 {
		catalogs = []knowl.PageSnapshot{index}
	}
	catalogByPath := make(map[string]knowl.PageSnapshot, len(catalogs))
	for _, catalog := range catalogs {
		catalogByPath[strings.TrimPrefix(catalog.Path, "wiki/")] = catalog
	}
	edges := make(map[string][]string, len(catalogs))
	for catalogPath, catalog := range catalogByPath {
		destinations, malformed := knowlwiki.IndexDestinations(catalog.Content, 4096)
		if malformed {
			code := "catalog.malformed"
			if catalogPath == rootCatalogBundlePath {
				code = "index.malformed"
			}
			findings = append(findings, knowl.LintFinding{Code: code, Severity: lintError, Path: catalog.Path, Message: "catalog contains malformed or excessive links"})
		}
		for _, destination := range destinations {
			target, external, valid := knowlwiki.ResolveIndexDestination(catalogPath, destination)
			if !valid {
				findings = append(findings, knowl.LintFinding{Code: "catalog.target_escape", Severity: lintError, Path: catalog.Path, Message: "catalog target escapes or is invalid"})
				continue
			}
			if external {
				continue
			}
			if _, catalogExists := catalogByPath[target]; !catalogExists {
				if _, pageExists := pagePaths[target]; !pageExists {
					code := "catalog.broken_target"
					if catalogPath == rootCatalogBundlePath {
						code = "index.broken_page"
					}
					findings = append(findings, knowl.LintFinding{Code: code, Severity: lintError, Path: catalog.Path, Message: "catalog target does not exist"})
					continue
				}
			}
			edges[catalogPath] = append(edges[catalogPath], target)
		}
		sort.Strings(edges[catalogPath])
	}
	state := make(map[string]uint8, len(catalogs))
	var visit func(string)
	visit = func(catalogPath string) {
		state[catalogPath] = 1
		for _, target := range edges[catalogPath] {
			if _, catalog := catalogByPath[target]; !catalog {
				continue
			}
			if state[target] == 1 {
				findings = append(findings, knowl.LintFinding{Code: "catalog.cycle", Severity: lintError, Path: catalogByPath[catalogPath].Path, Message: "catalog hierarchy contains a cycle"})
				continue
			}
			if state[target] == 0 {
				visit(target)
			}
		}
		state[catalogPath] = 2
	}
	catalogPaths := make([]string, 0, len(catalogByPath))
	for catalogPath := range catalogByPath {
		catalogPaths = append(catalogPaths, catalogPath)
	}
	sort.Strings(catalogPaths)
	for _, catalogPath := range catalogPaths {
		if state[catalogPath] == 0 {
			visit(catalogPath)
		}
	}
	reachable := make(map[string]struct{})
	queue := []string{rootCatalogBundlePath}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if _, seen := reachable[current]; seen {
			continue
		}
		reachable[current] = struct{}{}
		queue = append(queue, edges[current]...)
	}
	for _, page := range snapshot.Pages {
		pagePath := strings.TrimPrefix(page.Path, "wiki/")
		if _, exists := reachable[pagePath]; !exists {
			findings = append(findings, knowl.LintFinding{Code: "index.missing_page", Severity: lintWarning, Path: index.Path, PageID: page.ID, Message: "canonical page is not listed in index"})
		}
		if _, exists := incoming[page.ID]; !exists {
			if _, indexed := reachable[pagePath]; !indexed {
				findings = append(findings, knowl.LintFinding{Code: "page.orphan", Severity: lintWarning, Path: page.Path, PageID: page.ID, Message: "page has no incoming wiki link or index entry"})
			}
		}
	}
	for _, link := range snapshot.Links {
		if _, exists := pageIDs[link.To]; !exists {
			findings = append(findings, knowl.LintFinding{Code: "link.broken", Severity: lintError, PageID: link.From, Message: "wiki link points to a missing page", SourceRefs: []string{string(link.To)}})
		}
	}
	return findings
}

type logRecord struct {
	OperationID  string   `json:"operation_id"`
	Generation   string   `json:"generation"`
	SchemaDigest string   `json:"schema_digest"`
	SourceRefs   []string `json:"source_refs"`
	Files        []string `json:"files"`
}

func lintLog(inspection knowl.WorkspaceInspection) []knowl.LintFinding {
	findings := make([]knowl.LintFinding, 0)
	type commitIdentity struct{ operationID, generation string }
	seenCommits := make(map[commitIdentity]logRecord)
	limits := okf.DefaultLimits()
	if len(inspection.Log.Content) > limits.MaxBytes && len(inspection.Log.Content) <= okf.MaxLogBytes {
		limits.MaxBytes = len(inspection.Log.Content)
	}
	logDocument, err := okf.ValidateLog("log.md", []byte(inspection.Log.Content), limits)
	if err != nil {
		return []knowl.LintFinding{{Code: "log.malformed", Severity: lintError, Path: inspection.Log.Path, Message: "log is not a valid OKF date-grouped update log"}}
	}
	for _, group := range logDocument.Groups {
		for _, entry := range group.Entries {
			record, valid := parseLogAudit(entry)
			if !valid {
				findings = append(findings, knowl.LintFinding{Code: "log.malformed", Severity: lintError, Path: inspection.Log.Path, Message: "log entry is not a complete structured commit record"})
				continue
			}
			// An operation can be planned again against a different snapshot.
			identity := commitIdentity{record.OperationID, record.Generation}
			if previous, exists := seenCommits[identity]; exists {
				severity := lintError
				if previous.SchemaDigest == record.SchemaDigest && slices.Equal(previous.SourceRefs, record.SourceRefs) && slices.Equal(previous.Files, record.Files) {
					severity = lintWarning
				}
				findings = append(findings, knowl.LintFinding{Code: "log.duplicate_operation", Severity: severity, Path: inspection.Log.Path, Message: "log repeats an operation and generation"})
			} else {
				seenCommits[identity] = record
			}
			if record.SchemaDigest != inspection.Snapshot.SchemaDigest {
				findings = append(findings, knowl.LintFinding{Code: "log.schema_mismatch", Severity: lintError, Path: inspection.Log.Path, Message: "log entry schema digest differs from the current schema"})
			}
			if !sort.StringsAreSorted(record.Files) {
				findings = append(findings, knowl.LintFinding{Code: "log.order", Severity: lintError, Path: inspection.Log.Path, Message: "log entry file list is not deterministic"})
			}
			// Files are historical commit targets, including deletions; they
			// need not exist in the current canonical snapshot.
		}
	}
	return findings
}

func parseLogAudit(entry string) (logRecord, bool) {
	const (
		prefix   = "<!-- knowl:"
		suffix   = "-->"
		maxBytes = 128 << 10
	)
	start := strings.LastIndex(entry, prefix)
	if start < 0 || !strings.HasSuffix(strings.TrimSpace(entry), suffix) {
		return logRecord{}, false
	}
	raw := strings.TrimSpace(strings.TrimSuffix(entry[start+len(prefix):], suffix))
	if raw == "" || len(raw) > maxBytes {
		return logRecord{}, false
	}
	var record logRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil || record.OperationID == "" || record.Generation == "" {
		return logRecord{}, false
	}
	return record, true
}

func (service *LintService) suggestions(ctx context.Context, inspection knowl.WorkspaceInspection, existing []knowl.LintFinding) []knowl.LintFinding {
	schema, err := service.content.Schema(ctx, inspection.Scope)
	if err != nil {
		return []knowl.LintFinding{{Code: "lint.provider_unavailable", Severity: lintWarning, Message: "optional maintainer lint could not read schema"}}
	}
	summaryBytes, _ := json.Marshal(existing)
	digest := sha256.Sum256(summaryBytes)
	source := knowl.AcceptedSource{Scope: inspection.Scope, Source: knowl.SourceRef{Adapter: "lint", ID: "workspace"}, Version: knowl.SourceVersion{Version: "snapshot", Digest: hex.EncodeToString(digest[:])}}
	pages := append([]knowl.PageSnapshot(nil), inspection.Snapshot.Pages...)
	if len(pages) > service.limits.Pages {
		pages = pages[:service.limits.Pages]
	}
	for index := range pages {
		pages[index].Content = truncateRunes(pages[index].Content, service.limits.Characters)
	}
	plan, err := service.maintainer.Plan(ctx, knowl.MaintenanceInput{Scope: inspection.Scope, Schema: schema, Source: source, SourceText: truncateRunes(string(summaryBytes), service.limits.Characters), Pages: pages, Limits: service.limits})
	if err != nil {
		return []knowl.LintFinding{{Code: "lint.provider_failed", Severity: lintWarning, Message: "optional maintainer lint failed without changing canonical content"}}
	}
	findings := make([]knowl.LintFinding, 0, len(plan.Edits))
	for _, edit := range plan.Edits {
		findings = append(findings, knowl.LintFinding{Code: "lint.suggestion", Severity: lintInfo, Path: edit.Path, Message: "optional maintainer suggested a reviewable edit", Suggestion: true})
	}
	return findings
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func sortLintFindings(findings []knowl.LintFinding) {
	sort.Slice(findings, func(left, right int) bool {
		if findings[left].Code == findings[right].Code {
			if findings[left].Path == findings[right].Path {
				if findings[left].PageID == findings[right].PageID {
					return findings[left].Message < findings[right].Message
				}
				return findings[left].PageID < findings[right].PageID
			}
			return findings[left].Path < findings[right].Path
		}
		return findings[left].Code < findings[right].Code
	})
}
