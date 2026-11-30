package knowl_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sourcellms "github.com/baldaworks/knowl/internal/source/llmstxt"
	knowl "github.com/baldaworks/knowl/pkg/knowl"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/provider"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

const runtimeLLMSTxtHost = "wi.example.test"

type runtimeLLMSTxtFixture struct {
	Manifest  string                       `json:"manifest"`
	Pages     []struct{ URL, Body string } `json:"pages"`
	Aggregate string                       `json:"aggregate"`
}

type runtimeLLMSTxtSite struct {
	mu               sync.Mutex
	manifest         string
	pages            map[string]string
	failPath         string
	aggregateCalls   int
	notModifiedCalls int
	pageBodyBytes    int
	initialBodyBytes int
	server           *httptest.Server
	baseURL          *url.URL
}

func newRuntimeLLMSTxtSite(t *testing.T) (*runtimeLLMSTxtSite, *sourcellms.Client) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "internal", "source", "llmstxt", "testdata", "wi-kg.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture runtimeLLMSTxtFixture
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	site := &runtimeLLMSTxtSite{manifest: fixture.Manifest, pages: make(map[string]string, len(fixture.Pages))}
	for _, page := range fixture.Pages {
		parsed, parseErr := url.Parse(page.URL)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		site.pages[parsed.Path] = page.Body
		site.initialBodyBytes += len(page.Body)
	}
	certificate, leaf := runtimeLLMSTxtCertificate(t, runtimeLLMSTxtHost)
	server := httptest.NewUnstartedServer(http.HandlerFunc(site.serveHTTP))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	site.server = server
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	site.baseURL = &url.URL{Scheme: "https", Host: net.JoinHostPort(runtimeLLMSTxtHost, serverURL.Port())}
	site.manifest = strings.Replace(site.manifest, "Base URL: https://wi.example.test/", "Base URL: "+site.baseURL.String()+"/", 1)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	client := &sourcellms.Client{
		Resolver: runtimeResolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host != runtimeLLMSTxtHost {
				return nil, fmt.Errorf("unexpected host")
			}
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}),
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
		TLSConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		Timeout:   time.Second,
	}
	return site, client
}

type runtimeResolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (function runtimeResolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return function(ctx, host)
}

func runtimeLLMSTxtCertificate(t *testing.T, host string) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}),
	)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, leaf
}

func (site *runtimeLLMSTxtSite) serveHTTP(writer http.ResponseWriter, request *http.Request) {
	site.mu.Lock()
	defer site.mu.Unlock()
	writer.Header().Set("Content-Type", "text/markdown")
	switch request.URL.Path {
	case "/llms.txt":
		_, _ = writer.Write([]byte(site.manifest))
	case "/llms-full.txt":
		site.aggregateCalls++
		_, _ = writer.Write([]byte("aggregate must not be fetched"))
	case site.failPath:
		http.Error(writer, "fixture failure", http.StatusServiceUnavailable)
	default:
		body, ok := site.pages[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body)))
		writer.Header().Set("ETag", etag)
		writer.Header().Set("Last-Modified", "Mon, 30 Nov 2026 12:00:00 GMT")
		if request.Header.Get("If-None-Match") == etag {
			site.notModifiedCalls++
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		site.pageBodyBytes += len(body)
		_, _ = writer.Write([]byte(body))
	}
}

func (site *runtimeLLMSTxtSite) manifestURL() string {
	return site.baseURL.ResolveReference(&url.URL{Path: "/llms.txt"}).String()
}

func (site *runtimeLLMSTxtSite) fail(path string) {
	site.mu.Lock()
	site.failPath = path
	site.mu.Unlock()
}

func (site *runtimeLLMSTxtSite) removeLast() {
	site.mu.Lock()
	defer site.mu.Unlock()
	site.failPath = ""
	site.manifest = strings.Replace(site.manifest, "- [Article 80](articles/80.md)\n", "", 1)
}

func (site *runtimeLLMSTxtSite) aggregateFetches() int {
	site.mu.Lock()
	defer site.mu.Unlock()
	return site.aggregateCalls
}

func (site *runtimeLLMSTxtSite) cacheStats() (notModified, bodyBytes, initialBytes int) {
	site.mu.Lock()
	defer site.mu.Unlock()
	return site.notModifiedCalls, site.pageBodyBytes, site.initialBodyBytes
}

func TestRuntimeLLMSTxtSourceLifecycle(t *testing.T) {
	ctx := context.Background()
	site, client := newRuntimeLLMSTxtSite(t)
	workspace := t.TempDir()
	config := knowl.DefaultConfig()
	config.Workspace = workspace
	config.StorePath = filepath.Join(workspace, ".knowl", "state.sqlite")
	config.Sources = []domain.Source{{
		ID: "wi-kg", Type: domain.SourceTypeLLMSTxt, Enabled: true,
		Config: domain.SourceConfig{LLMSTxt: &domain.LLMSTxtSourceConfig{URL: site.manifestURL()}},
		Sync:   domain.SourceSyncPolicy{MaxDocuments: 1000},
	}}
	maintainer := &runtimeCountingMaintainer{delegate: provider.Fixture{}}
	newHost := func() *knowl.Host {
		t.Helper()
		adapter := sourcellms.NewAdapter(filepath.Join(workspace, ".knowl", "cache", "llms-txt"), client)
		host, err := knowl.New(ctx, knowl.Options{
			Config: config, Maintainer: maintainer,
			SourceAdapters: map[domain.SourceType]app.SourceAdapter{domain.SourceTypeLLMSTxt: adapter},
		})
		if err != nil {
			t.Fatal(err)
		}
		return host
	}

	host := newHost()
	initial, err := host.SyncSource(ctx, "wi-kg")
	if err != nil || initial.Run.Counts.Added != 80 {
		t.Fatalf("initial sync=%#v error=%v", initial, err)
	}
	detail, err := host.Operator().Source(ctx, "wi-kg", app.OperatorListOptions{Limit: 100})
	if err != nil || len(detail.Documents.Items) != 80 || detail.Documents.NextCursor != "" || site.aggregateFetches() != 0 {
		t.Fatalf("initial documents=%d cursor=%q aggregate=%d error=%v", len(detail.Documents.Items), detail.Documents.NextCursor, site.aggregateFetches(), err)
	}
	raw, found := runtimeRawDocumentContent(t, host, config.Scope, "wi-kg", detail.Documents.Items[0].ID)
	if !found || !strings.Contains(string(raw), "license: CC-BY-SA-4.0") {
		t.Fatalf("raw Markdown was not accepted byte-preserving: found=%v body=%q", found, raw)
	}
	drain, err := host.Drain(ctx)
	if err != nil || drain.Total != 80 || drain.Completed != 80 || maintainer.callCount() != 80 {
		t.Fatalf("initial drain=%#v model_calls=%d error=%v", drain, maintainer.callCount(), err)
	}
	status, err := host.SourceStatus(ctx, "wi-kg")
	if err != nil || status.Maintenance.Counts.Committed != 80 {
		t.Fatalf("initial status=%#v error=%v", status, err)
	}

	// One failed remote document cannot retire or replace the successful snapshot.
	site.fail("/articles/11.md")
	failed, err := host.SyncSource(ctx, "wi-kg")
	if err == nil || failed.Run.Status != domain.SyncStatusFailed {
		t.Fatalf("failed sync=%#v error=%v", failed, err)
	}
	retained, err := host.Operator().Source(ctx, "wi-kg", app.OperatorListOptions{Limit: 100})
	if err != nil || len(retained.Documents.Items) != 80 || maintainer.callCount() != 80 {
		t.Fatalf("failed-scan retention documents=%d model_calls=%d error=%v", len(retained.Documents.Items), maintainer.callCount(), err)
	}

	// A stable manifest removal drives the normal document tombstone lifecycle.
	site.removeLast()
	removed, err := host.SyncSource(ctx, "wi-kg")
	if err != nil || removed.Run.Counts.Deleted != 1 {
		t.Fatalf("removal sync=%#v error=%v", removed, err)
	}
	active, err := host.Operator().Source(ctx, "wi-kg", app.OperatorListOptions{Limit: 100})
	activeCount, deletedCount := 0, 0
	for _, document := range active.Documents.Items {
		if document.Deleted {
			deletedCount++
		} else {
			activeCount++
		}
	}
	if err != nil || activeCount != 79 || deletedCount != 1 {
		t.Fatalf("documents after retirement active=%d deleted=%d error=%v", activeCount, deletedCount, err)
	}
	shutdownHost(t, host)

	// Reopening the production Host and replaying equal bytes is fully converged.
	restarted := newHost()
	defer shutdownHost(t, restarted)
	replayed, err := restarted.SyncSource(ctx, "wi-kg")
	if err != nil || replayed.Changed {
		t.Fatalf("restart replay=%#v error=%v", replayed, err)
	}
	replayDrain, err := restarted.Drain(ctx)
	if err != nil || replayDrain.Total != 0 || maintainer.callCount() != 80 {
		t.Fatalf("restart drain=%#v model_calls=%d error=%v", replayDrain, maintainer.callCount(), err)
	}
	restartedStatus, err := restarted.SourceStatus(ctx, "wi-kg")
	if err != nil || restartedStatus.Maintenance.Counts.Committed != 79 || restartedStatus.Maintenance.Counts.Queued != 0 {
		t.Fatalf("restart status=%#v error=%v", restartedStatus, err)
	}
	notModified, bodyBytes, initialBytes := site.cacheStats()
	if notModified == 0 || bodyBytes != initialBytes {
		t.Fatalf("conditional cache not_modified=%d network_body_bytes=%d initial_bytes=%d", notModified, bodyBytes, initialBytes)
	}
}
