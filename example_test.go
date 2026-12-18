package httpretry_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/talav/httpretry"
)

// The provider rejects the first request and accepts subsequent attempts.
func limitedServer(retryAfter string) *httptest.Server {
	var calls atomic.Int32

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}
		w.WriteHeader(http.StatusOK)
	}))
}

func ExampleTransport() {
	server := limitedServer("0")
	defer server.Close()

	client := &http.Client{
		Transport: &httpretry.Transport{},
		Timeout:   30 * time.Second,
	}

	// Retry-After: 0 allows another attempt immediately.
	resp, err := client.Get(server.URL)
	if err != nil {
		fmt.Println(err)

		return
	}
	defer func() { _ = resp.Body.Close() }()

	fmt.Println(resp.StatusCode)
	// Output: 200
}

func ExampleRateLimitTransport() {
	server := limitedServer("0")
	defer server.Close()

	client := &http.Client{
		Transport: &httpretry.RateLimitTransport{RequestsPerMinute: 120},
		Timeout:   30 * time.Second,
	}

	// The limiter alone makes one attempt, even when a retry is allowed.
	resp, err := client.Get(server.URL)
	if err != nil {
		fmt.Println(err)

		return
	}
	defer func() { _ = resp.Body.Close() }()

	fmt.Println(resp.StatusCode)
	// Output: 429
}

func Example() {
	server := limitedServer("60")
	defer server.Close()

	limiter := &httpretry.RateLimitTransport{RequestsPerMinute: 120}
	client := &http.Client{
		Transport: &httpretry.Transport{Base: limiter},
		Timeout:   30 * time.Second,
	}

	// The server delay exceeds MaxWait. The caller gets the 429 immediately
	// and the shared limiter delays new requests for one minute.
	resp, err := client.Get(server.URL)
	if err != nil {
		fmt.Println(err)

		return
	}
	defer func() { _ = resp.Body.Close() }()

	fmt.Println(resp.StatusCode, resp.Header.Get("Retry-After"))
	// Output: 429 60
}
