package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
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
}
