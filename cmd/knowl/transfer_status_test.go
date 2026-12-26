package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/baldaworks/knowl/internal/httpapi/server"
	"github.com/baldaworks/knowl/pkg/knowl"
	"github.com/baldaworks/knowl/pkg/knowl/provider"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestTransferStatusCommands(t *testing.T) { testTransferStatusCommands(t, "") }
func testTransferStatusCommands(t *testing.T, dsn string) {
	ctx := t.Context()
	original := newLocalSourceSession
	t.Cleanup(func() { newLocalSourceSession = original })
	cfg := knowl.DefaultConfig()
	cfg.Workspace = t.TempDir()
	cfg.StorePath = filepath.Join(cfg.Workspace, "status.sqlite")
	if dsn != "" {
		cfg.StoreDriver = "postgres"
		cfg.PostgresDSN = dsn
		cfg.StorePath = ""
	}
	old := domain.SourceOwner{Adapter: domain.SourceAdapterFilesystem, SourceID: commandEngineeringSourceID}
	missing := domain.SourceOwner{Adapter: domain.SourceAdapterFilesystem, SourceID: "old-docs"}
	cfg.Sources = []domain.Source{{ID: old.SourceID, Type: domain.SourceTypeFilesystem, Enabled: true, Config: domain.SourceConfig{Filesystem: &domain.FilesystemSourceConfig{Root: t.TempDir()}}}}
	open := func() *knowl.Host {
		host, err := knowl.New(ctx, knowl.Options{Config: cfg, Maintainer: provider.Fixture{}})
		if err != nil {
			t.Fatal(err)
		}
		return host
	}
	for _, name := range []string{"one.md", "two.md"} {
		if err := os.WriteFile(filepath.Join(cfg.Sources[0].Config.Filesystem.Root, name), []byte("# private-canary "+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	initial := open()
	if _, err := initial.SyncSource(ctx, old.SourceID); err != nil {
		t.Fatal(err)
	}
	if err := initial.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	cfg.Sources = []domain.Source{{ID: old.SourceID, Type: domain.SourceTypeGit, Enabled: true, Supersedes: []domain.SourceOwner{old, missing}, Config: domain.SourceConfig{Git: &domain.GitSourceConfig{Remote: "https://example.test/wiki.git", Ref: "main"}}}}
	fresh := cfg.Sources[0]
	fresh.ID = "fresh"
	fresh.Supersedes = []domain.SourceOwner{{Adapter: domain.SourceAdapterFilesystem, SourceID: "previous"}}
	cfg.Sources = append(cfg.Sources, fresh)
	newLocalSourceSession = func(context.Context) (localSourceSession, error) {
		return localSourceSession{Host: open(), ShutdownTimeout: time.Second}, nil
	}
	type view struct {
		Transfers []domain.TransferStatus `json:"transfers"`
	}
	for _, test := range []struct {
		args  []string
		route string
		want  int
	}{
		{[]string{"fresh"}, "/operator/v1/sources/fresh", 1},
		{[]string{commandEngineeringSourceID}, "/operator/v1/sources/engineering?limit=1", 2},
		{[]string{commandEngineeringSourceID, retirementAdapterFlag, string(old.Adapter)}, "/operator/v1/source-retirement?adapter=wiki-filesystem&source_id=engineering", 1},
	} {
		var output bytes.Buffer
		command := newSourceStatusCommand()
		command.SetArgs(test.args)
		command.SetOut(&output)
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		var cli, api view
		if err := json.Unmarshal(output.Bytes(), &cli); err != nil || len(cli.Transfers) != test.want {
			t.Fatal(err, cli)
		}
		host := open()
		handler := server.WithOperatorAuth(server.NewOperatorHandler(host.Operator(), func() bool { return true }), "test-token")
		request := httptest.NewRequest(http.MethodGet, test.route, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, request)
		if rr.Code != http.StatusUnauthorized {
			t.Fatal(rr.Code)
		}
		rr = httptest.NewRecorder()
		request.Header.Set("Authorization", "Bearer test-token")
		handler.ServeHTTP(rr, request)
		if len(test.args) == 1 {
			var basic struct {
				Type   domain.SourceType `json:"type"`
				Status domain.SyncStatus `json:"status"`
			}
			var detail domain.OperatorSourceDetail
			if err := json.Unmarshal(output.Bytes(), &basic); err != nil || basic.Type != domain.SourceTypeGit || basic.Status != "" {
				t.Fatal("pre-sync successor", err, basic)
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil || detail.Source.Status != nil {
				t.Fatal("unexpected previous adapter status", err, detail.Source)
			}
		}
		if test.want == 2 {
			var legacy struct {
				Source    domain.OperatorSourceSummary                        `json:"source"`
				Documents domain.OperatorList[domain.OperatorDocumentSummary] `json:"documents"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &legacy); err != nil || legacy.Source.ID != old.SourceID || len(legacy.Documents.Items) != 1 || legacy.Documents.NextCursor == "" {
				t.Fatal(err, legacy)
			}
			query := func(cursor string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, test.route+"&cursor="+url.QueryEscape(cursor), nil)
				r.Header = request.Header.Clone()
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			var second domain.OperatorSourceDetail
			next := query(legacy.Documents.NextCursor)
			if err := json.Unmarshal(next.Body.Bytes(), &second); err != nil || next.Code != http.StatusOK || len(second.Documents.Items) != 1 || second.Documents.Items[0].ID == legacy.Documents.Items[0].ID || second.Documents.NextCursor != "" || !reflect.DeepEqual(second.Transfers, cli.Transfers) {
				t.Fatal(err, second)
			}
			if w := query("broken"); w.Code != http.StatusBadRequest {
				t.Fatal(w.Code)
			}
		}
		if err := host.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &api); err != nil || rr.Code != http.StatusOK || !reflect.DeepEqual(cli, api) {
			t.Fatal(err, rr.Code, api, cli)
		}
		for _, info := range api.Transfers {
			if info.Phase != "pending" || info.Successor.Adapter != domain.SourceAdapterGit || info.Predecessor.Adapter != old.Adapter {
				t.Fatal(info)
			}
		}
	}
	checkReadOnlyTransfers(t, open(), cfg)
}

// Share one already initialized host so the snapshot excludes startup reconciliation.
type statusSession struct{ localSourceHost }

func (statusSession) Stop(context.Context) error { return nil }

func checkReadOnlyTransfers(t *testing.T, host *knowl.Host, cfg knowl.Config) {
	t.Helper()
	ctx := t.Context()
	defer func() { _ = host.Stop(ctx) }()
	driver, path := defaultStore, cfg.StorePath
	if cfg.PostgresDSN != "" {
		driver, path = "pgx", cfg.PostgresDSN
	}
	db, err := sql.Open(driver, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if driver == defaultStore {
		// The host may still hold its startup transaction on another connection.
		db.SetMaxOpenConns(1)
		if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO knowl_source_supersession(scope,predecessor_adapter,predecessor_id,successor_adapter,successor_id,phase,generation)
 SELECT 'foreign',predecessor_adapter,'foreign-canary',successor_adapter,successor_id,phase,generation FROM knowl_source_supersession WHERE predecessor_id='engineering'`,
		`UPDATE knowl_operations SET failure_reason='secret-canary',failure_diagnostics='diagnostic-canary' WHERE operation_id=(SELECT MIN(operation_id) FROM knowl_operations)`,
		`INSERT INTO knowl_retirement_operation_owners(operation_id,scope,source_adapter,source_id,retirement_generation,page_id,transfer_counts)
 SELECT o.operation_id,l.scope,l.adapter,l.source_id,l.retirement_generation,'hidden-canary','proof-canary' FROM knowl_source_lifecycle l JOIN knowl_operations o ON o.scope=l.scope
 WHERE l.adapter='wiki-filesystem' AND l.source_id='engineering' AND o.failure_reason='secret-canary'`,
	} {
		res, e := db.ExecContext(ctx, statement)
		if e != nil {
			t.Fatal(e)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatal(n)
		}
	}
	snapshot := func() string {
		t.Helper()
		var out bytes.Buffer
		for _, q := range []string{
			"SELECT * FROM knowl_operations ORDER BY operation_id",
			"SELECT * FROM knowl_source_lifecycle ORDER BY scope,adapter,source_id",
			"SELECT * FROM knowl_source_supersession ORDER BY scope,predecessor_adapter,predecessor_id",
			"SELECT * FROM knowl_retirement_operation_owners ORDER BY operation_id,source_adapter,source_id",
		} {
			rows, e := db.QueryContext(ctx, q)
			if e != nil {
				t.Fatal(e)
			}
			cols, e := rows.Columns()
			if e != nil {
				t.Fatal(e)
			}
			values := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			for rows.Next() {
				if e := rows.Scan(dest...); e != nil {
					t.Fatal(e)
				}
				if e := json.NewEncoder(&out).Encode(values); e != nil {
					t.Fatal(e)
				}
			}
			if e := rows.Err(); e != nil {
				t.Fatal(e)
			}
		}
		return out.String()
	}
	before := snapshot()
	newLocalSourceSession = func(context.Context) (localSourceSession, error) {
		return localSourceSession{Host: statusSession{host}, ShutdownTimeout: time.Second}, nil
	}
	handler := server.WithOperatorAuth(server.NewOperatorHandler(host.Operator(), func() bool { return true }), "private-canary")
	safe := func(raw []byte) {
		t.Helper()
		var value any
		if e := json.Unmarshal(raw, &value); e != nil {
			t.Fatal(e)
		}
		normalized, e := json.Marshal(value)
		if e != nil || strings.Contains(string(normalized), "canary") {
			t.Fatal("private marker escaped", e)
		}
	}
	for range 2 {
		var output bytes.Buffer
		command := newSourceStatusCommand()
		command.SetArgs([]string{commandEngineeringSourceID})
		command.SetOut(&output)
		if e := command.Execute(); e != nil {
			t.Fatal(e)
		}
		safe(output.Bytes())
		var cli domain.SourceStatus
		if e := json.Unmarshal(output.Bytes(), &cli); e != nil || len(cli.Transfers) != 2 {
			t.Fatal(e)
		}
		if cli.Transfers[0].Unknown+cli.Transfers[1].Unknown != 1 {
			t.Fatal("invalid transfer proof did not reach summary")
		}
		for _, route := range []string{"/operator/v1/sources/engineering", "/operator/v1/sources/engineering?cursor=secret-canary"} {
			r := httptest.NewRequest(http.MethodGet, route, nil)
			r.Header.Set("Authorization", "Bearer private-canary")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			safe(w.Body.Bytes())
			if r.URL.RawQuery != "" {
				if w.Code != http.StatusBadRequest {
					t.Fatal(w.Code)
				}
				continue
			}
			var api domain.OperatorSourceDetail
			if e := json.Unmarshal(w.Body.Bytes(), &api); e != nil || w.Code != http.StatusOK || !reflect.DeepEqual(cli.Transfers, api.Transfers) {
				t.Fatal(e, w.Code)
			}
		}
	}
	var errorOutput bytes.Buffer
	missing := newSourceStatusCommand()
	missing.SilenceUsage = true
	missing.SetErr(&errorOutput)
	missing.SetOut(&errorOutput)
	missing.SetArgs([]string{"foreign-canary"})
	if e := missing.Execute(); e == nil || strings.Contains(e.Error()+errorOutput.String(), "canary") {
		t.Fatal("unsanitized CLI error")
	}
	if before != snapshot() {
		t.Fatal("status changed durable state")
	}
}
