package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldaworks/knowl/internal/httpapi/knowlapi"
	"github.com/baldaworks/knowl/pkg/knowl"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	contentfs "github.com/baldaworks/knowl/pkg/knowl/content/fs"
	"github.com/baldaworks/knowl/pkg/knowl/provider"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

const (
	defaultScopeName        = "default"
	infrastructureScopeName = "infrastructure"
)

func TestHostConfigDecodesOperationalTimeouts(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: "provider: codex\ntimeouts:\n  projection_rebuild: 1h\n  hierarchy: 65m\n"})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if config.Timeouts != (knowl.TimeoutsConfig{ProjectionRebuild: time.Hour, Hierarchy: 65 * time.Minute}) {
		t.Fatalf("operational timeouts were not decoded: %+v", config.Timeouts)
	}
}

func TestDocumentedLLMSTxtSourceConfigLoads(t *testing.T) {
	example, err := os.ReadFile(filepath.Join(testRepoRoot(t), "docs", "examples", "llms-txt-source.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	working := t.TempDir()
	t.Chdir(working)
	clearKnowlEnv(t)
	directory := filepath.Join(working, ".config", appName)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), example, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, err := loadConfig(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := configFromContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sources := configuredSources(loaded.Document.Knowl.Sources)
	if len(sources) != 1 || sources[0].Type != domain.SourceTypeLLMSTxt || sources[0].Config.LLMSTxt == nil || sources[0].Config.LLMSTxt.URL != "https://wi.kg/" {
		t.Fatalf("sources=%+v", sources)
	}
}

func TestLoadConfigUsesDefaultInternalIngestPolicyWhenConfigOmitsIt(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: "provider: codex\n"})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("hostConfig() error: %v", err)
	}
	if config.IngestOptions.AutoApply {
		t.Fatal("hostConfig().IngestOptions.AutoApply = true, want default review-first false")
	}
}

func TestHostConfigIncludesOperatorToken(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: "provider: codex\noperator:\n  token: local-secret\n"})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("hostConfig() error: %v", err)
	}
	if config.OperatorToken != "local-secret" {
		t.Fatalf("hostConfig().OperatorToken = %q, want local-secret", config.OperatorToken)
	}
}

func TestHostConfigDecodesTwoTypedSources(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: `provider: codex
workspace:
  path: knowledge
sources:
  - id: engineering
    type: filesystem
    filesystem:
      root: wiki-engineering
      include: ["docs/*.md", "**/*.md"]
      flavor: obsidian
      uri_base: https://wiki.example.test/engineering
    sync:
      on_start: true
      interval: 1m
  - id: operations
    type: filesystem
    enabled: false
    filesystem:
      root: wiki-operations
`})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("hostConfig() error: %v", err)
	}
	if len(config.Sources) != 2 {
		t.Fatalf("sources = %d, want 2", len(config.Sources))
	}
	engineering, operations := config.Sources[0], config.Sources[1]
	if !engineering.Enabled || engineering.Sync.Interval != time.Minute || engineering.Config.Filesystem.Flavor != domain.SourceFlavorObsidian {
		t.Fatalf("engineering source = %#v", engineering)
	}
	if operations.Enabled {
		t.Fatal("operations enabled = true, want explicit false")
	}
	if engineering.ConfigDigest == "" || operations.ConfigDigest == "" {
		t.Fatal("source config digests must be populated")
	}
}

func TestHostConfigNormalizesSourceMaxDocuments(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: `provider: codex
workspace:
  path: knowledge
sources:
  - id: default-limit
    type: filesystem
    filesystem:
      root: wiki-default
  - id: minimum-limit
    type: filesystem
    filesystem:
      root: wiki-minimum
    sync:
      max_documents: 1
`})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("hostConfig() error: %v", err)
	}
	if got := config.Sources[0].Sync.MaxDocuments; got != app.DefaultSourceMaxDocuments {
		t.Fatalf("omitted MaxDocuments = %d, want %d", got, app.DefaultSourceMaxDocuments)
	}
	if got := config.Sources[1].Sync.MaxDocuments; got != 1 {
		t.Fatalf("minimum MaxDocuments = %d, want 1", got)
	}

	scopedCtx := loadTestConfig(t, testConfigOptions{knowl: `provider: codex
workspace:
  path: knowledge
default_scope: large
scopes:
  large:
    sources:
      - id: maximum-limit
        type: filesystem
        filesystem:
          root: wiki-maximum
        sync:
          max_documents: 50000
`})
	scopedConfig, err := hostConfig(scopedCtx)
	if err != nil {
		t.Fatalf("scoped hostConfig() error: %v", err)
	}
	registry, err := scopedConfig.ScopeRegistry()
	if err != nil {
		t.Fatalf("ScopeRegistry() error: %v", err)
	}
	large, err := registry.Resolve("large")
	if err != nil {
		t.Fatalf("Resolve(large) error: %v", err)
	}
	if got := large.Sources[0].Sync.MaxDocuments; got != app.MaximumSourceDocuments {
		t.Fatalf("maximum MaxDocuments = %d, want %d", got, app.MaximumSourceDocuments)
	}
}

func TestLoadConfigRejectsInvalidSourceMaxDocuments(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "zero", value: "0"},
		{name: "negative", value: "-1"},
		{name: "above maximum", value: "50001"},
		{name: "float", value: strconv.FormatFloat(1.5, 'f', 1, 64)},
		{name: "boolean", value: strconv.FormatBool(true)},
		{name: "string", value: `"1000"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := tryLoadTestConfig(t, testConfigOptions{knowl: `provider: codex
sources:
  - id: wiki
    type: filesystem
    filesystem:
      root: wiki
    sync:
      max_documents: ` + test.value})
			if !errors.Is(err, app.ErrSourceInvalid) {
				t.Fatalf("loadConfig(max_documents=%s) error = %v, want ErrSourceInvalid", test.value, err)
			}
		})
	}
}

func TestHostConfigDecodesMultipleScopes(t *testing.T) {
	const sharedScopeSourceID = "shared"

	ctx := loadTestConfig(t, testConfigOptions{knowl: `provider: codex
workspace:
  path: knowledge
default_scope: default
scopes:
  default:
    ref: legacy-team
    sources:
      - id: shared
        type: filesystem
        filesystem:
          root: wiki-default
  infrastructure:
    sources:
      - id: shared
        type: filesystem
        filesystem:
          root: wiki-infrastructure
`})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("hostConfig() error: %v", err)
	}
	registry, err := config.ScopeRegistry()
	if err != nil {
		t.Fatalf("ScopeRegistry() error: %v", err)
	}
	contexts := registry.All()
	if len(contexts) != 2 || contexts[0].Name != defaultScopeName || contexts[1].Name != infrastructureScopeName {
		t.Fatalf("scope contexts = %#v", contexts)
	}
	if contexts[0].Ref != "legacy-team" || contexts[1].Ref != "scope:infrastructure" {
		t.Fatalf("scope refs = %q, %q", contexts[0].Ref, contexts[1].Ref)
	}
	if len(contexts[0].Sources) != 1 || len(contexts[1].Sources) != 1 ||
		contexts[0].Sources[0].ID != sharedScopeSourceID || contexts[1].Sources[0].ID != sharedScopeSourceID {
		t.Fatalf("scope sources = %#v", contexts)
	}
}

func TestHostConfigCLIActiveScopeDoesNotChangeConfiguredDefault(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: `provider: codex
workspace:
  path: knowledge
default_scope: default
scopes:
  default:
    ref: legacy-team
  infrastructure:
    ref: infrastructure-team
`})
	ctx = context.WithValue(ctx, cliScopeContextKey{}, domain.ScopeName(infrastructureScopeName))
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := config.ResolveAuthorizedScope(ctx, config.ActiveScopeName, app.OperationRead)
	if err != nil || selected.Name != infrastructureScopeName || selected.Ref != "infrastructure-team" {
		t.Fatalf("selected scope=%+v err=%v", selected, err)
	}
	registry, err := config.ScopeRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if registry.DefaultName() != defaultScopeName || registry.Default().Ref != "legacy-team" {
		t.Fatalf("configured default changed: %+v", registry.Default())
	}
}

func TestCheckedInTwoSourceFixtureLoadsThroughProductionConfig(t *testing.T) {
	repoRoot := testRepoRoot(t)
	fixture, err := os.ReadFile(filepath.Join(repoRoot, "cmd", "knowl", "testdata", "two-sources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	clearKnowlEnv(t)
	configDir := filepath.Join(workingDir, ".config", appName)
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, err := loadConfig(context.Background(), "", "")
	if err != nil {
		t.Fatalf("load checked-in two-source fixture: %v", err)
	}
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("normalize checked-in two-source fixture: %v", err)
	}
	if len(config.Sources) != 2 || !config.Sources[0].Enabled || !config.Sources[1].Enabled {
		t.Fatalf("fixture sources = %#v", config.Sources)
	}
	if config.Sources[0].Sync.Interval != time.Minute || config.Sources[1].Sync.Interval != 5*time.Minute {
		t.Fatalf("fixture sync policies = %#v, %#v", config.Sources[0].Sync, config.Sources[1].Sync)
	}
}

func TestSourcePriorityConfig(t *testing.T) {
	for _, tc := range []struct {
		field string
		want  domain.SourcePriority
	}{
		{"", domain.SourcePriorityNormal}, {"priority: normal", domain.SourcePriorityNormal}, {"priority: high", domain.SourcePriorityHigh}, {"priority: ''", ""}, {"priority: urgent", ""},
	} {
		t.Run(tc.field, func(t *testing.T) {
			ctx, err := tryLoadTestConfig(t, testConfigOptions{knowl: "provider: codex\nsources:\n  - id: example\n    type: filesystem\n    " + tc.field + "\n    filesystem:\n      root: ../example\n"})
			if tc.want == "" {
				if !errors.Is(err, app.ErrSourceInvalid) {
					t.Fatalf("load error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := hostConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Sources[0].Priority; got != tc.want {
				t.Fatalf("priority = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHostConfigRejectsSourceWorkspaceOverlap(t *testing.T) {
	ctx := loadTestConfig(t, testConfigOptions{knowl: `provider: codex
workspace:
  path: knowledge
sources:
  - id: engineering
    type: filesystem
    filesystem:
      root: knowledge/sources
`})
	_, err := hostConfig(ctx)
	if err == nil || !strings.Contains(err.Error(), "overlaps workspace") {
		t.Fatalf("hostConfig() error = %v, want overlap rejection", err)
	}
}

func TestLoadConfigRejectsRemovedIngestConfig(t *testing.T) {
	_, err := tryLoadTestConfig(t, testConfigOptions{
		knowl: "provider: codex\ningest:\n  auto_apply: true\n",
	})
	if err == nil {
		t.Fatal("loadConfig() error = nil, want removed-section rejection")
	}
	if !strings.Contains(err.Error(), "knowl.ingest is not supported") {
		t.Fatalf("loadConfig() error = %q, want ingest rejection", err)
	}
}

func TestLoadConfigRejectsRemovedMaintenanceConfig(t *testing.T) {
	_, err := tryLoadTestConfig(t, testConfigOptions{
		knowl: "provider: codex\nmaintenance:\n  auto_apply: true\n",
	})
	if err == nil {
		t.Fatal("loadConfig() error = nil, want removed-section rejection")
	}
	if !strings.Contains(err.Error(), "knowl.maintenance is not supported") {
		t.Fatalf("loadConfig() error = %q, want maintenance rejection", err)
	}
}

func TestPublicIngestStillExposesCompletedResultWithoutConfigPolicy(t *testing.T) {
	workspace, err := contentfs.New(t.TempDir())
	if err != nil {
		t.Fatalf("new workspace: %v", err)
	}
	if err := workspace.Init(); err != nil {
		t.Fatalf("init workspace: %v", err)
	}
	schema, err := workspace.Schema(context.Background(), "local")
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}

	ctx := loadTestConfig(t, testConfigOptions{
		knowl: "provider: codex\nworkspace:\n  path: " + strconvQuote(workspace.Root()) + "\n",
	})
	config, err := hostConfig(ctx)
	if err != nil {
		t.Fatalf("hostConfig() error: %v", err)
	}
	if config.IngestOptions.AutoApply {
		t.Fatal("hostConfig().IngestOptions.AutoApply = true, want default false")
	}
	config.ListenAddr = loopbackListenAddr
	fixture := commandWorkflowFixture{
		config: config,
		schema: schema,
		maintainer: provider.Fixture{Result: domain.ModelEditPlan{
			SchemaDigest: schema.Digest,
			SourceRefs:   []string{smokeSourceRef},
			Edits:        []domain.FileEdit{{Path: smokePagePath, Content: []byte(smokePageContent)}},
		}},
	}
	withLocalWorkflowSessionFactory(t, fixture.newSessionFactory(t))

	inputPath := writeJSONFixture(t, knowlapi.IngestRequest{
		Content:        pointerTo(smokeSourceText),
		Origin:         pointerTo(smokeSourceID),
		IdempotencyKey: pointerTo(smokeSourceVersion),
	})

	stdout, stderr, err := executeCLICommand(newIngestCommand(), []string{workflowInputFlagUsage, inputPath}, nil)
	if err != nil {
		t.Fatalf("ingest Execute() error: %v", err)
	}
	if strings.TrimSpace(stderr) != "" {
		t.Fatalf("ingest stderr = %q, want empty", stderr)
	}
	var result knowlapi.IngestResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode ingest output: %v", err)
	}
	if result.Status != knowlapi.IngestResultStatusCompleted {
		t.Fatalf("ingest status = %q, want %q", result.Status, knowlapi.IngestResultStatusCompleted)
	}
	if _, err := os.Stat(fixture.pagePath(smokePagePath)); err != nil {
		t.Fatalf("committed page stat = %v, want present", err)
	}
}

type testConfigOptions struct {
	knowl string
}

func loadTestConfig(t *testing.T, options testConfigOptions) context.Context {
	t.Helper()

	ctx, err := tryLoadTestConfig(t, options)
	if err != nil {
		t.Fatalf("loadConfig() error: %v", err)
	}
	return ctx
}

func tryLoadTestConfig(t *testing.T, options testConfigOptions) (context.Context, error) {
	t.Helper()

	workingDir := t.TempDir()
	t.Chdir(workingDir)
	clearKnowlEnv(t)
	configDir := filepath.Join(workingDir, ".config", appName)
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("create config directory: %v", err)
	}
	config := "runtime:\n  providers:\n    codex:\n      type: codex_acp\n      codex_acp:\n        model: gpt-5-codex\nknowl:\n" + indentYAML(strings.TrimSpace(options.knowl), "  ") + "\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return loadConfig(context.Background(), "", "")
}

func indentYAML(value, prefix string) string {
	lines := strings.Split(value, "\n")
	for index := range lines {
		lines[index] = prefix + lines[index]
	}
	return strings.Join(lines, "\n")
}

func strconvQuote(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

func TestConfiguredSupersedes(t *testing.T) {
	const source = "provider: codex\nsources:\n  - id: wiki\n    type: git\n    git: {remote: https://example.org/wiki.git, ref: refs/heads/main}\n"
	before, err := hostConfig(loadTestConfig(t, testConfigOptions{knowl: source}))
	if err != nil {
		t.Fatal(err)
	}
	after, err := hostConfig(loadTestConfig(t, testConfigOptions{knowl: source + "    supersedes: [{adapter: wiki-filesystem, id: wiki}, {adapter: git, id: old}]\n"}))
	if err != nil {
		t.Fatal(err)
	}
	mapped, err := hostConfig(loadTestConfig(t, testConfigOptions{knowl: source + "    supersedes: [{adapter: wiki-filesystem, id: wiki}]\n    document_renames: [{from: Old%2DPath.md, to: New/Page.md}]\n"}))
	if err != nil {
		t.Fatal(err)
	}
	m := mapped.Sources[0]
	if len(m.DocumentRenames) != 1 || m.DocumentRenames[0].From != "Old%2DPath.md" || m.DocumentRenames[0].To != "New/Page.md" || m.ConfigDigest != before.Sources[0].ConfigDigest {
		t.Fatal("invalid document mapping or changed source identity")
	}
	got := after.Sources[0]
	if len(got.Supersedes) != 2 || got.Supersedes[0].SourceID != "old" || got.ConfigDigest != before.Sources[0].ConfigDigest {
		t.Fatal("wrong predecessors or changed Git digest")
	}
	for _, invalid := range []string{"[{adapter: git, id: wiki}]", "[{adapter: git, id: old, scope: elsewhere}]", "[{adapter: git}]", "[{adapter: unknown, id: old}]"} {
		ctx, err := tryLoadTestConfig(t, testConfigOptions{knowl: source + "    supersedes: " + invalid + "\n"})
		if err == nil {
			_, err = hostConfig(ctx)
		}
		if err == nil {
			t.Fatalf("accepted invalid supersedes %s", invalid)
		}
	}
}
