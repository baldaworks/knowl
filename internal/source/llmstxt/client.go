// Package llmstxt implements the bounded, manifest-driven HTTPS source.
package llmstxt

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
)

const (
	ClassInvalidManifest  = "invalid_manifest"
	ClassUnsupportedMedia = "unsupported_media"
	ClassForbiddenTarget  = "forbidden_target"
	ClassRedirectPolicy   = "redirect_policy"
	ClassLimit            = "limit"
	ClassHTTPTransient    = "http_transient"
	ClassUnstableSnapshot = "unstable_snapshot"

	ManifestLimit     = int64(1 << 20)
	DocumentLimit     = int64(4 << 20)
	TotalLimit        = int64(64 << 20)
	MaxRedirects      = 5
	RequestTimeout    = 30 * time.Second
	ScanTimeout       = 10 * time.Minute
	MaxConcurrency    = 4
	schemeHTTPS       = "https"
	mediaMarkdown     = "text/markdown"
	mediaPlain        = "text/plain"
	headerContentType = "Content-Type"
)

// Error is a bounded, redacted remote-source failure.
type Error struct {
	Class string
	cause error
}

func (e *Error) Error() string             { return "llms-txt fetch failed: " + e.Class }
func (e *Error) Unwrap() error             { return e.cause }
func (e *Error) FailureClass() string      { return e.Class }
func fail(class string, cause error) error { return &Error{Class: class, cause: cause} }

type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}
type DialContext func(context.Context, string, string) (net.Conn, error)

// Budget applies the aggregate transfer limit across one scan.
type Budget struct {
	mu    sync.Mutex
	used  int64
	limit int64
}

func NewBudget(limit int64) *Budget {
	if limit <= 0 {
		limit = TotalLimit
	}
	return &Budget{limit: limit}
}
func (b *Budget) reserve(n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || b.used+n > b.limit {
		return fail(ClassLimit, nil)
	}
	b.used += n
	return nil
}

func (b *Budget) claim(maximum int64) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.used
	if maximum <= 0 || remaining <= 0 {
		return 0, fail(ClassLimit, nil)
	}
	claimed := min(maximum, remaining)
	b.used += claimed
	return claimed, nil
}

func (b *Budget) release(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	b.mu.Unlock()
}

// Response contains only validated response metadata and bounded bytes.
type Response struct {
	URL    *url.URL
	Status int
	Header http.Header
	Body   []byte
}

// Client is an SSRF-resistant HTTP reader. Resolver and Dial are injectable for deterministic tests.
type Client struct {
	Resolver  Resolver
	Dial      DialContext
	TLSConfig *tls.Config
	Timeout   time.Duration
}

func NewClient() *Client {
	return &Client{Resolver: net.DefaultResolver, Dial: (&net.Dialer{}).DialContext, Timeout: RequestTimeout}
}

// Get fetches one allowed HTTPS URL without proxy, cookies, credentials, or implicit decompression.
func (c *Client) Get(ctx context.Context, raw, origin string, allowed []string, limit int64, budget *Budget, headers http.Header) (Response, error) {
	if limit <= 0 {
		return Response{}, fail(ClassLimit, nil)
	}
	originURL, err := url.Parse(origin)
	if err != nil {
		return Response{}, fail(ClassForbiddenTarget, err)
	}
	target, err := url.Parse(raw)
	if err != nil {
		return Response{}, fail(ClassForbiddenTarget, err)
	}
	allowedSet := map[string]struct{}{}
	for _, h := range allowed {
		allowedSet[strings.ToLower(h)] = struct{}{}
	}
	if err := validateURL(target, originURL, allowedSet); err != nil {
		return Response{}, err
	}
	resolver := c.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dial := c.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport := &http.Transport{Proxy: nil, DisableCompression: true, TLSClientConfig: cloneTLSConfig(c.TLSConfig), DialContext: func(dctx context.Context, network, address string) (net.Conn, error) {
		host, port, splitErr := net.SplitHostPort(address)
		if splitErr != nil {
			return nil, fail(ClassForbiddenTarget, splitErr)
		}
		ips, lookupErr := resolver.LookupIPAddr(dctx, host)
		if lookupErr != nil || len(ips) == 0 {
			return nil, fail(ClassHTTPTransient, lookupErr)
		}
		for _, item := range ips {
			if !publicIP(item.IP) {
				return nil, fail(ClassForbiddenTarget, nil)
			}
		}
		return dial(dctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}}
	defer transport.CloseIdleConnections()
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = RequestTimeout
	}
	client := &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > MaxRedirects {
			return fail(ClassRedirectPolicy, nil)
		}
		if err := validateURL(req.URL, originURL, allowedSet); err != nil {
			return fail(ClassRedirectPolicy, err)
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return Response{}, fail(ClassForbiddenTarget, err)
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		var typed *Error
		if errors.As(err, &typed) {
			return Response{}, typed
		}
		return Response{}, fail(ClassHTTPTransient, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return Response{URL: resp.Request.URL, Status: resp.StatusCode, Header: resp.Header.Clone()}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Response{}, fail(ClassHTTPTransient, nil)
	}
	if resp.ContentLength > limit {
		return Response{}, fail(ClassLimit, nil)
	}
	body, err := readResponseBody(resp.Body, limit, resp.ContentLength, budget)
	if err != nil {
		var typed *Error
		if errors.As(err, &typed) {
			return Response{}, typed
		}
		return Response{}, fail(ClassHTTPTransient, err)
	}
	return Response{URL: resp.Request.URL, Status: resp.StatusCode, Header: resp.Header.Clone(), Body: body}, nil
}

func cloneTLSConfig(config *tls.Config) *tls.Config {
	if config == nil {
		return nil
	}
	return config.Clone()
}

// readResponseBody reserves known Content-Length bodies before the first read.
// Unknown-length bodies reserve each read window before touching the transport.
func readResponseBody(reader io.Reader, limit, contentLength int64, budget *Budget) ([]byte, error) {
	if contentLength >= 0 {
		if contentLength > limit {
			return nil, fail(ClassLimit, nil)
		}
		if budget != nil {
			if err := budget.reserve(contentLength); err != nil {
				return nil, err
			}
		}
		body := make([]byte, contentLength)
		if _, err := io.ReadFull(reader, body); err != nil {
			return nil, err
		}
		return body, nil
	}
	return readUnknownLength(reader, limit, budget)
}

func readUnknownLength(reader io.Reader, limit int64, budget *Budget) ([]byte, error) {
	if limit < 0 {
		return nil, fail(ClassLimit, nil)
	}
	body := make([]byte, 0, min(limit, 32<<10))
	buffer := make([]byte, 32<<10)
	for {
		remaining := limit - int64(len(body))
		if remaining <= 0 {
			if err := probeEOF(reader); err != nil {
				return nil, err
			}
			return body, nil
		}
		readSize := min(int64(len(buffer)), remaining)
		claimed := readSize
		if budget != nil {
			var claimErr error
			claimed, claimErr = budget.claim(readSize)
			if claimErr != nil {
				if err := probeEOF(reader); err != nil {
					return nil, err
				}
				return body, nil
			}
			readSize = claimed
		}
		n, err := reader.Read(buffer[:int(readSize)])
		if budget != nil && int64(n) < claimed {
			budget.release(claimed - int64(n))
		}
		if n > 0 {
			body = append(body, buffer[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return body, nil
			}
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
}

// probeEOF distinguishes a response exactly at a body or aggregate boundary
// from one byte over it. The sentinel byte is never accepted into the body or
// charged to the accepted transfer budget; observing any byte fails the scan.
func probeEOF(reader io.Reader) error {
	var sentinel [1]byte
	n, err := reader.Read(sentinel[:])
	if n > 0 {
		return fail(ClassLimit, nil)
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return io.ErrNoProgress
}

func validateURL(target, origin *url.URL, allowed map[string]struct{}) error {
	if target == nil || origin == nil || target.Scheme != schemeHTTPS || target.Host == "" || target.User != nil || target.Fragment != "" || net.ParseIP(target.Hostname()) != nil {
		return fail(ClassForbiddenTarget, nil)
	}
	host, hostErr := canonicalHostname(target.Hostname())
	originHost, originErr := canonicalHostname(origin.Hostname())
	if hostErr != nil || originErr != nil {
		return fail(ClassForbiddenTarget, nil)
	}
	if host == originHost && effectivePort(target) != effectivePort(origin) {
		return fail(ClassForbiddenTarget, nil)
	}
	if host != originHost {
		if _, ok := allowed[host]; !ok {
			return fail(ClassForbiddenTarget, nil)
		}
	}
	if port := target.Port(); port != "" {
		if _, err := strconv.Atoi(port); err != nil {
			return fail(ClassForbiddenTarget, err)
		}
	}
	return nil
}

func canonicalHostname(raw string) (string, error) {
	value, err := idna.Lookup.ToASCII(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), "."))
	if err != nil || value == "" || len(value) > 253 {
		return "", errors.New("invalid hostname")
	}
	for _, label := range strings.Split(value, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid hostname")
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return "", errors.New("invalid hostname")
			}
		}
	}
	return value, nil
}

func effectivePort(value *url.URL) string {
	if value.Port() != "" {
		return value.Port()
	}
	if value.Scheme == schemeHTTPS {
		return "443"
	}
	return ""
}

func publicIP(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

// nonPublicPrefixes follows the fail-closed IANA special-purpose policy. Some
// entries are globally routable in narrow contexts, but none are ordinary
// public content origins and permitting them would weaken the SSRF boundary.
var nonPublicPrefixes = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
	"192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24", "192.168.0.0/16",
	"192.175.48.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
	"224.0.0.0/4", "240.0.0.0/4",
	"::/128", "::1/128", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64",
	"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7",
	"5f00::/16", "2620:4f:8000::/48", "fec0::/10", "fe80::/10", "ff00::/8",
)

func mustPrefixes(values ...string) []netip.Prefix {
	result := make([]netip.Prefix, len(values))
	for index, value := range values {
		result[index] = netip.MustParsePrefix(value)
	}
	return result
}
