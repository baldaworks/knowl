package llmstxt

import (
	"bytes"
	"errors"
	"net"
	"net/url"
	"sync"
	"testing"
)

const exactBudgetBody = "four"

func TestValidateURLPolicy(t *testing.T) {
	origin, _ := url.Parse("https://example.test/llms.txt")
	tests := []struct {
		raw     string
		allowed map[string]struct{}
		class   string
	}{
		{"https://example.test/page", nil, ""},
		{"https://cdn.example.test/page", map[string]struct{}{"cdn.example.test": {}}, ""},
		{"https://other.test/page", nil, ClassForbiddenTarget},
		{"http://example.test/page", nil, ClassForbiddenTarget},
		{"https://user@example.test/page", nil, ClassForbiddenTarget},
		{"https://127.0.0.1/page", nil, ClassForbiddenTarget},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			target, _ := url.Parse(tc.raw)
			err := validateURL(target, origin, tc.allowed)
			if tc.class == "" && err != nil {
				t.Fatal(err)
			}
			if tc.class != "" {
				var typed *Error
				if !errors.As(err, &typed) || typed.Class != tc.class {
					t.Fatalf("error=%v", err)
				}
			}
		})
	}
}

func TestPublicIPRejectsProtectedNetworks(t *testing.T) {
	tests := []struct {
		name   string
		values []string
	}{
		{"unspecified", []string{"0.0.0.0", "::"}},
		{"private", []string{"10.0.0.1", "172.16.0.1", "192.168.0.1", "fc00::1", "fec0::1"}},
		{"shared", []string{"100.64.0.1", "100.127.255.254"}},
		{"loopback", []string{"127.0.0.1", "::1"}},
		{"link-local", []string{"169.254.1.1", "fe80::1"}},
		{"benchmark", []string{"198.18.0.1", "198.19.255.254"}},
		{"documentation", []string{"192.0.2.1", "198.51.100.1", "203.0.113.1", "2001:db8::1", "3fff::1"}},
		{"protocol-assignment", []string{"192.0.0.1", "192.31.196.1", "192.52.193.1", "192.175.48.1", "64:ff9b::1", "100::1", "2001::1", "2002::1", "5f00::1", "2620:4f:8000::1"}},
		{"multicast-reserved", []string{"224.0.0.1", "240.0.0.1", "ff00::1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, raw := range tc.values {
				if publicIP(net.ParseIP(raw)) {
					t.Errorf("accepted %s", raw)
				}
			}
		})
	}
	for _, raw := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111", "2001:4860:4860::8888"} {
		if !publicIP(net.ParseIP(raw)) {
			t.Errorf("public address rejected: %s", raw)
		}
	}
}

func TestBudgetFailsWithoutPartialReservation(t *testing.T) {
	b := NewBudget(4)
	if err := b.reserve(4); err != nil {
		t.Fatal(err)
	}
	err := b.reserve(1)
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != ClassLimit || b.used != 4 {
		t.Fatalf("error=%v used=%d", err, b.used)
	}
}

type countingReader struct {
	reader *bytes.Reader
	read   int64
}

func newCountingReader(body []byte) *countingReader {
	return &countingReader{reader: bytes.NewReader(body)}
}

func (reader *countingReader) Read(target []byte) (int, error) {
	n, err := reader.reader.Read(target)
	reader.read += int64(n)
	return n, err
}

func TestReadResponseBodyBudgetBoundary(t *testing.T) {
	budget := NewBudget(4)
	exact := newCountingReader([]byte(exactBudgetBody))
	body, err := readResponseBody(exact, 4, 4, budget)
	if err != nil || string(body) != exactBudgetBody || budget.used != 4 || exact.read != 4 {
		t.Fatalf("body=%q used=%d read=%d error=%v", body, budget.used, exact.read, err)
	}
	over := newCountingReader([]byte("x"))
	_, err = readResponseBody(over, 1, 1, budget)
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != ClassLimit || budget.used != 4 || over.read != 0 {
		t.Fatalf("error=%v used=%d read=%d", err, budget.used, over.read)
	}
}

func TestReadResponseBodyDocumentLimitRejectsBeforeRead(t *testing.T) {
	budget := NewBudget(10)
	reader := newCountingReader([]byte("12345"))
	_, err := readResponseBody(reader, 4, 5, budget)
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != ClassLimit || budget.used != 0 || reader.read != 0 {
		t.Fatalf("error=%v used=%d read=%d", err, budget.used, reader.read)
	}
}

func TestReadResponseBodyConcurrentBudgetNeverOverreads(t *testing.T) {
	budget := NewBudget(64)
	start := make(chan struct{})
	results := make(chan error, MaxConcurrency)
	readers := make([]*countingReader, MaxConcurrency)
	var workers sync.WaitGroup
	for index := range MaxConcurrency {
		readers[index] = newCountingReader(bytes.Repeat([]byte{'x'}, 17))
		workers.Add(1)
		go func(reader *countingReader) {
			defer workers.Done()
			<-start
			_, err := readResponseBody(reader, 17, 17, budget)
			results <- err
		}(readers[index])
	}
	close(start)
	workers.Wait()
	close(results)
	successes, limited := 0, 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		var typed *Error
		if errors.As(err, &typed) && typed.Class == ClassLimit {
			limited++
			continue
		}
		t.Fatalf("unexpected error: %v", err)
	}
	var totalRead int64
	for _, reader := range readers {
		totalRead += reader.read
	}
	if successes != 3 || limited != 1 || budget.used != 51 || totalRead != 51 {
		t.Fatalf("successes=%d limited=%d used=%d read=%d", successes, limited, budget.used, totalRead)
	}
}

func TestReadResponseBodyUnknownLengthBoundary(t *testing.T) {
	budget := NewBudget(4)
	exact := newCountingReader([]byte("1234"))
	body, err := readResponseBody(exact, 4, -1, budget)
	if err != nil || string(body) != "1234" || budget.used != 4 || exact.read != 4 {
		t.Fatalf("body=%q error=%v used=%d read=%d", body, err, budget.used, exact.read)
	}

	overBudget := NewBudget(4)
	over := newCountingReader([]byte("12345"))
	_, err = readResponseBody(over, 10, -1, overBudget)
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != ClassLimit || overBudget.used != 4 || over.read != 5 {
		t.Fatalf("error=%v used=%d read=%d", err, overBudget.used, over.read)
	}
}
