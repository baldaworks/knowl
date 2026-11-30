package llmstxt

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

const tlsFixtureHost = "source.example.test"

type resolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (function resolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return function(ctx, host)
}

type tlsClientFixture struct {
	server    *httptest.Server
	client    *Client
	origin    string
	dialMu    sync.Mutex
	dialed    []string
	resolver  resolverFunc
	publicIP  net.IP
	serverURL *url.URL
}

func newTLSClientFixture(t *testing.T) *tlsClientFixture {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/markdown", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set(headerContentType, mediaMarkdown)
		_, _ = writer.Write([]byte(exactBudgetBody))
	})
	mux.HandleFunc("/redirect", func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, "/markdown", http.StatusFound)
	})
	mux.HandleFunc("/redirect-external", func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, "https://other.example.test/markdown", http.StatusFound)
	})
	mux.HandleFunc("/html", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set(headerContentType, "text/html")
		_, _ = writer.Write([]byte(`<html><head><link rel="alternate" type="text/markdown" href="/alternate.md"></head></html>`))
	})
	mux.HandleFunc("/alternate.md", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set(headerContentType, mediaMarkdown)
		_, _ = writer.Write([]byte("alternate"))
	})
	mux.HandleFunc("/status", func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "remote detail must stay hidden", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/slow", func(writer http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		writer.Header().Set(headerContentType, mediaMarkdown)
		_, _ = writer.Write([]byte("late"))
	})
	mux.HandleFunc("/bytes", func(writer http.ResponseWriter, request *http.Request) {
		size, _ := strconv.Atoi(request.URL.Query().Get("n"))
		writer.Header().Set(headerContentType, mediaMarkdown)
		writer.Header().Set("Content-Length", strconv.Itoa(size))
		_, _ = writer.Write(make([]byte, size))
	})
	mux.HandleFunc("/chunked", func(writer http.ResponseWriter, request *http.Request) {
		size, _ := strconv.Atoi(request.URL.Query().Get("n"))
		writer.Header().Set(headerContentType, mediaMarkdown)
		writer.(http.Flusher).Flush()
		_, _ = writer.Write(make([]byte, size))
	})

	certificate, leaf := newTLSCertificate(t, tlsFixtureHost)
	server := httptest.NewUnstartedServer(mux)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	fixture := &tlsClientFixture{server: server, publicIP: net.ParseIP("93.184.216.34"), serverURL: serverURL}
	fixture.resolver = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != tlsFixtureHost {
			return nil, errors.New("unexpected host")
		}
		return []net.IPAddr{{IP: fixture.publicIP}}, nil
	}
	fixture.client = &Client{
		Resolver: fixture.resolver,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			fixture.dialMu.Lock()
			fixture.dialed = append(fixture.dialed, address)
			fixture.dialMu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
		TLSConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		Timeout:   time.Second,
	}
	fixture.origin = "https://" + net.JoinHostPort(tlsFixtureHost, serverURL.Port()) + "/llms.txt"
	return fixture
}

func newTLSCertificate(t *testing.T, host string) (tls.Certificate, *x509.Certificate) {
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

func (fixture *tlsClientFixture) target(path string) string {
	return "https://" + net.JoinHostPort(tlsFixtureHost, fixture.serverURL.Port()) + path
}

func (fixture *tlsClientFixture) dialAddresses() []string {
	fixture.dialMu.Lock()
	defer fixture.dialMu.Unlock()
	return append([]string(nil), fixture.dialed...)
}

func TestClientGetTLSRedirectAlternateAndPinning(t *testing.T) {
	fixture := newTLSClientFixture(t)
	response, err := fixture.client.Get(t.Context(), fixture.target("/markdown"), fixture.origin, nil, 4, NewBudget(4), nil)
	if err != nil || string(response.Body) != exactBudgetBody {
		t.Fatalf("initial response=%q error=%v", response.Body, err)
	}
	redirected, err := fixture.client.Get(t.Context(), fixture.target("/redirect"), fixture.origin, nil, 4, NewBudget(4), nil)
	if err != nil || redirected.URL.Path != "/markdown" || string(redirected.Body) != exactBudgetBody {
		t.Fatalf("redirect response=%#v error=%v", redirected, err)
	}
	entry := Entry{URL: fixture.target("/html"), Title: "HTML"}
	alternate, err := FetchRepresentation(t.Context(), fixture.client, entry, fixture.origin, nil, NewBudget(256), nil)
	if err != nil || alternate.URL.Path != "/alternate.md" || string(alternate.Body) != "alternate" {
		t.Fatalf("alternate response=%#v error=%v", alternate, err)
	}
	for _, address := range fixture.dialAddresses() {
		host, _, splitErr := net.SplitHostPort(address)
		if splitErr != nil || host != fixture.publicIP.String() {
			t.Fatalf("dial was not pinned to validated address: %q", address)
		}
	}
}

func TestClientGetRejectsRedirectEscapeAndDNSRebinding(t *testing.T) {
	fixture := newTLSClientFixture(t)
	_, err := fixture.client.Get(t.Context(), fixture.target("/redirect-external"), fixture.origin, nil, DocumentLimit, NewBudget(TotalLimit), nil)
	assertFailureClass(t, err, ClassRedirectPolicy)

	dialed := false
	fixture.client.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: fixture.publicIP}, {IP: net.ParseIP("100.64.0.1")}}, nil
	})
	fixture.client.Dial = func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("must not dial")
	}
	_, err = fixture.client.Get(t.Context(), fixture.target("/markdown"), fixture.origin, nil, DocumentLimit, NewBudget(TotalLimit), nil)
	assertFailureClass(t, err, ClassForbiddenTarget)
	if dialed {
		t.Fatal("mixed public/non-public DNS answer reached dialer")
	}
}

func TestClientGetBoundsStatusAndTimeout(t *testing.T) {
	fixture := newTLSClientFixture(t)
	budget := NewBudget(7)
	first, err := fixture.client.Get(t.Context(), fixture.target("/bytes?n=4"), fixture.origin, nil, 4, budget, nil)
	if err != nil || len(first.Body) != 4 {
		t.Fatalf("first body=%d error=%v", len(first.Body), err)
	}
	_, err = fixture.client.Get(t.Context(), fixture.target("/bytes?n=4"), fixture.origin, nil, 4, budget, nil)
	assertFailureClass(t, err, ClassLimit)
	if budget.used != 4 {
		t.Fatalf("aggregate budget used=%d", budget.used)
	}
	_, err = fixture.client.Get(t.Context(), fixture.target("/bytes?n=5"), fixture.origin, nil, 4, NewBudget(10), nil)
	assertFailureClass(t, err, ClassLimit)
	_, err = fixture.client.Get(t.Context(), fixture.target("/status"), fixture.origin, nil, DocumentLimit, NewBudget(TotalLimit), nil)
	assertFailureClass(t, err, ClassHTTPTransient)

	fixture.client.Timeout = 10 * time.Millisecond
	_, err = fixture.client.Get(t.Context(), fixture.target("/slow"), fixture.origin, nil, DocumentLimit, NewBudget(TotalLimit), nil)
	assertFailureClass(t, err, ClassHTTPTransient)
}

func TestClientGetUnknownLengthBoundaryAndConcurrency(t *testing.T) {
	fixture := newTLSClientFixture(t)
	exact, err := fixture.client.Get(t.Context(), fixture.target("/chunked?n=4"), fixture.origin, nil, 4, NewBudget(4), nil)
	if err != nil || len(exact.Body) != 4 {
		t.Fatalf("exact body=%d error=%v", len(exact.Body), err)
	}
	_, err = fixture.client.Get(t.Context(), fixture.target("/chunked?n=5"), fixture.origin, nil, 4, NewBudget(4), nil)
	assertFailureClass(t, err, ClassLimit)

	budget := NewBudget(64)
	start := make(chan struct{})
	results := make(chan error, MaxConcurrency)
	var workers sync.WaitGroup
	for range MaxConcurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			response, getErr := fixture.client.Get(t.Context(), fixture.target("/chunked?n=16"), fixture.origin, nil, 16, budget, nil)
			if getErr == nil && len(response.Body) != 16 {
				getErr = errors.New("unexpected body length")
			}
			results <- getErr
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	for getErr := range results {
		if getErr != nil {
			t.Fatalf("concurrent exact-boundary fetch: %v", getErr)
		}
	}
	if budget.used != 64 {
		t.Fatalf("accepted aggregate bytes=%d want=64", budget.used)
	}
}

func assertFailureClass(t *testing.T, err error, want string) {
	t.Helper()
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != want {
		t.Fatalf("error=%v class=%q want=%q", err, typedClass(typed), want)
	}
}

func typedClass(typed *Error) string {
	if typed == nil {
		return ""
	}
	return typed.Class
}
