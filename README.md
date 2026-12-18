# httpretry

[![tag](https://img.shields.io/github/tag/talav/httpretry.svg)](https://github.com/talav/httpretry/tags)
[![Go Reference](https://pkg.go.dev/badge/github.com/talav/httpretry.svg)](https://pkg.go.dev/github.com/talav/httpretry)
[![CI](https://github.com/talav/httpretry/workflows/HTTP%20Retry%20CI/badge.svg)](https://github.com/talav/httpretry/actions)
[![codecov](https://codecov.io/gh/talav/httpretry/graph/badge.svg)](https://codecov.io/gh/talav/httpretry)
[![License](https://img.shields.io/github/license/talav/httpretry)](./LICENSE)

`github.com/talav/httpretry` provides two transports for Go's `http.Client`. Use either on its own or combine them. The package requires Go 1.27 or later and uses only the standard library.

| Transport | What it controls | Zero value |
| --- | --- | --- |
| [`Transport`](#retries) | Whether and when to repeat a request | Up to three attempts on transient failures |
| [`RateLimitTransport`](#rate-limiting) | When callers sharing a quota can start requests | Shares HTTP 429 cooldowns without a fixed request rate |

## Quick start

Import `net/http`, `time` and `github.com/talav/httpretry`. Choose a configuration below and reuse the client across requests. `http.Client.Timeout` covers all attempts, waits, redirects and reading the final response body.

### Retry transient failures

```go
client := &http.Client{
	Transport: &httpretry.Transport{},
	Timeout:   30 * time.Second,
}
```

If a GET returns 429 with `Retry-After: 0`, the client can retry immediately. If the next attempt succeeds, the caller receives the 200 response. If all three attempts return 429, the caller receives the final 429 with its body open.

### Limit the request rate

```go
client := &http.Client{
	Transport: &httpretry.RateLimitTransport{RequestsPerMinute: 120},
	Timeout:   30 * time.Second,
}
```

At 120 requests per minute, the first request starts immediately and subsequent requests start at least 500 ms apart. Each request gets one attempt. A 429 can delay the next request.

### Count retries against the same quota

```go
limiter := &httpretry.RateLimitTransport{RequestsPerMinute: 120}
client := &http.Client{
	Transport: &httpretry.Transport{Base: limiter},
	Timeout:   30 * time.Second,
}
```

`Transport` calls `limiter.RoundTrip` on every attempt. For example, a 429 with `Retry-After: 60` exceeds the default five-second retry limit. The client returns the 429 immediately, and the limiter delays new requests for one minute.

Both transports accept a `Base` of type `http.RoundTripper`. A nil `Base` uses `http.DefaultTransport`. To reuse a custom transport for connections or authentication, set it as the innermost `Base`. Both forward `client.CloseIdleConnections()` when the underlying transport supports it.

## Retries

`Transport` retries a [replayable request](#methods-and-request-bodies) on HTTP 408, 429, 500, 502, 503 and 504 or a transient network failure. Use [retry conditions](#composing-retry-conditions) to change which results qualify.

| Field | Default | Behavior |
| --- | --- | --- |
| `Base` | `http.DefaultTransport` | Sends each attempt. |
| `MaxAttempts` | 3 | Counts calls to `Base.RoundTrip`, including the first. Each redirect starts a new count. Set to 1 to disable retries. |
| `MinWait` | 100 ms | Lower bound for local backoff. |
| `MaxWait` | 5 s | Maximum delay before a single retry. |
| `Methods` | GET, HEAD, OPTIONS, TRACE, PUT, DELETE | A non-nil slice replaces the entire list. |
| `ShouldRetry` | `httpretry.Default` | Selects which responses and transport errors to retry. |

Nonpositive attempt counts and waits select their defaults. If `MinWait` exceeds `MaxWait`, the transport lowers `MinWait` to `MaxWait`.

### Methods and request bodies

`Methods` controls retries only. The first request still goes through. Method names are case-sensitive, and an empty request method means GET. Use `[]string{http.MethodGet, http.MethodHead}` to restrict retries to reads or `[]string{}` to disable them entirely.

Enable POST or PATCH only on a client dedicated to operations the provider guarantees are safe to repeat. An `Idempotency-Key` header alone does not enable retries for those methods.

The first attempt uses the original request body. For a body other than nil or `http.NoBody`, each retry needs a fresh reader from `req.GetBody`. `http.NewRequestWithContext` supplies it for `*bytes.Reader`, `*bytes.Buffer` and `*strings.Reader`. The transport sends a one-shot stream once without buffering it. If `GetBody` fails, the transport returns the error before sending another request.

### Backoff and Retry-After

After a condition matches, the transport chooses a delay for the next attempt.

1. A valid `Retry-After` header replaces local backoff on any matching response. It accepts nonnegative whole seconds or an HTTP date. Zero and past dates allow an immediate retry, even with a positive `MinWait`.
2. With a missing or invalid header, the transport picks a random delay in the upper half of a doubling window, bounded by `MinWait` and `MaxWait`. The default waits are 100–200 ms before attempt two and 200–400 ms before attempt three.
3. If the delay exceeds `MaxWait` or would leave no time before the request deadline, the transport immediately returns the current response or error. For example, `Retry-After: 60` with the default five-second limit returns the response to the caller and skips the retry.
4. Once the delay fits, the transport closes the discarded response body and waits. Cancellation or deadline expiry during the wait stops the loop and returns the context error.

`MaxWait` limits a single retry delay. A rate limiter may still need to wait for a slot. Use a request deadline or `http.Client.Timeout` to bound the whole operation.

## Rate limiting

`RateLimitTransport` spaces request starts and shares HTTP 429 cooldowns. Share one `*httpretry.RateLimitTransport` across clients that use the same quota, such as one API key. Separate instances and processes have independent budgets.

| Field | Default | Behavior |
| --- | --- | --- |
| `Base` | `http.DefaultTransport` | Sends each request once. |
| `RequestsPerMinute` | 0 | A positive rate spaces starts evenly. Zero or less keeps only 429 cooldowns. |
| `FallbackWait` | 1 s | Shared cooldown after a 429 with a missing or invalid `Retry-After`. Nonpositive values use the default. |

Requests can be in flight together. Idle time does not accumulate credits for a burst. The limiter applies to every HTTP method, including methods that cannot be retried. Configure both transports before sharing them and never copy a limiter after first use.

### Shared cooldowns

A 429 pauses new starts for all callers using the limiter, including those already waiting. The cooldown still applies after the final attempt or when the server asks for a delay longer than `Transport.MaxWait`. A 503 can delay a retry of the current request without pausing other callers.

- A valid `Retry-After` specifies whole seconds or an HTTP date. Zero and past dates add no pause. A later response can extend a cooldown but cannot shorten it.
- Without a valid header, the limiter applies `FallbackWait` to the shared quota and `Transport` uses local backoff for the current request.
- Pacing, cooldown and backoff overlap. At 120 requests per minute, an immediate 429 with `Retry-After: 2` allows the next attempt after two seconds. The 500 ms spacing has already elapsed.
- Canceling a queued request leaves its slot available to the next caller. It does not reset the shared cooldown.

### Customize both transports

This client makes up to four attempts per request and retries only HTTP 429. If the server omits `Retry-After`, all callers pause for at least two seconds.

```go
limiter := &httpretry.RateLimitTransport{
	RequestsPerMinute: 120,
	FallbackWait:      2 * time.Second,
}
client := &http.Client{
	Transport: &httpretry.Transport{
		Base:        limiter,
		MaxAttempts: 4,
		MinWait:     time.Second,
		MaxWait:     time.Minute,
		ShouldRetry: httpretry.StatusCodes(http.StatusTooManyRequests),
	},
	Timeout: 2 * time.Minute,
}
```

## Composing retry conditions

**Setting `ShouldRetry` replaces the entire default condition**, including network retries. Use `Any` for alternatives and `All` for requirements that must hold together. Each example below configures the `Transport` field of a new client.

### Add 529 to the defaults

HTTP 500 already matches `Default`. If a provider also uses 529 for overload, add just that code. This preserves retries for 429, 503 and transient network failures.

```go
client := &http.Client{
	Transport: &httpretry.Transport{
		ShouldRetry: httpretry.Any(
			httpretry.Default,
			httpretry.StatusCodes(529),
		),
	},
	Timeout: 30 * time.Second,
}
```

### Retry only 500 and 529

Use `StatusCodes` alone for an exact list of HTTP responses. This also turns off retries for transport errors.

```go
client := &http.Client{
	Transport: &httpretry.Transport{
		ShouldRetry: httpretry.StatusCodes(500, 529),
	},
	Timeout: 30 * time.Second,
}
```

To keep transient network retries alongside those two codes, use `httpretry.Any(httpretry.NetworkError, httpretry.StatusCodes(500, 529))`.

### Require a provider header

Suppose a provider allows a retry on 500 or 529 only when it sends `X-Retryable: true`. The header name and value are specific to this example. You can check any provider header in the callback. Use `All` to require both the status and the header. Keep `NetworkError` outside that group because a failed connection has no response headers.

```go
retryable := func(resp *http.Response, _ error) bool {
	return resp != nil && resp.Header.Get("X-Retryable") == "true"
}

client := &http.Client{
	Transport: &httpretry.Transport{
		ShouldRetry: httpretry.Any(
			httpretry.NetworkError,
			httpretry.All(httpretry.StatusCodes(500, 529), retryable),
		),
	},
	Timeout: 30 * time.Second,
}
```

Using `Default` in place of `NetworkError` here would let a 500 bypass the header check. `Any` would stop as soon as `Default` matched. Checking the status alongside the header also prevents a 200 with `X-Retryable: true` from triggering another request.

### Let the provider veto a retry

If the provider uses `X-Retryable: false` to prohibit retries, check for that value explicitly. Put the veto first in `All`. A missing header leaves the defaults plus 529 in effect. A network error has no response, so `allowed` passes it to the remaining conditions.

```go
allowed := func(resp *http.Response, _ error) bool {
	return resp == nil || resp.Header.Get("X-Retryable") != "false"
}

client := &http.Client{
	Transport: &httpretry.Transport{
		ShouldRetry: httpretry.All(
			allowed,
			httpretry.Any(httpretry.Default, httpretry.StatusCodes(529)),
		),
	},
	Timeout: 30 * time.Second,
}
```

### Compare the results

These decisions assume a replayable GET with another attempt available and enough time to wait. The header column refers to `X-Retryable`.

| Result | Header | Default | Add 529 | Only 500 and 529 | Require header | Allow veto |
| --- | --- | --- | --- | --- | --- | --- |
| 500 | Missing | Retry | Retry | Retry | Stop | Retry |
| 500 | `false` | Retry | Retry | Retry | Stop | Stop |
| 529 | `true` | Stop | Retry | Retry | Retry | Retry |
| 529 | Missing | Stop | Retry | Retry | Stop | Retry |
| 429 | `true` | Retry | Retry | Stop | Stop | Retry |
| 200 | `true` | Stop | Stop | Stop | Stop | Stop |
| Connection reset | — | Retry | Retry | Stop | Retry | Retry |

## Writing a condition

A `Condition` is a function with the signature `func(resp *http.Response, err error) bool`. Return `true` to request another attempt. A match still has to fit the [wait and deadline limits](#backoff-and-retry-after).

- For an HTTP response, `resp` is non-nil and `err` is nil, even for 4xx and 5xx. The condition can also see successful responses. Treat the response as read-only. Inspect the status and headers without reading or closing the body.
- For a transport failure, `resp` is nil and `err` is the underlying error. Check for nil before accessing headers.
- The transport skips the callback when the method or body prevents replay, the last attempt has run, the request context is done, or the error matches `context.Canceled`.

| Condition | When it matches |
| --- | --- |
| `Default` | `NetworkError` or HTTP 408, 429, 500, 502, 503 or 504. |
| `NetworkError` | Temporary DNS failures, network timeouts, and interrupted or refused connections. |
| `StatusCodes(codes...)` | An HTTP response with one of the listed codes. `StatusCodes()` matches nothing. |
| `Any(conditions...)` | The first match wins, in argument order. `Any()` matches nothing. |
| `All(conditions...)` | Every condition must match, in argument order. Evaluation stops at the first failure. `All()` matches everything, including 2xx responses. |

`NetworkError` recognizes wrapped errors, including EOF, unexpected EOF, closed connections or pipes, connection resets, aborted connections and broken pipes. Missing DNS names and certificate verification failures fall outside the default rules.

A nil `ShouldRetry` selects `Default`. A nil entry inside `Any` or `All` counts as a failed match. Keep shared slices immutable and make callbacks safe for concurrent use.

## Responses and errors

The caller owns the final response body. Check `resp.StatusCode` and close `resp.Body` even on 4xx and 5xx responses. An HTTP error status alone produces a nil Go error. After the transport returns, the caller handles body read failures, incomplete pages and decoding errors.

`RoundTrip` returns the original error from the base transport or `GetBody`. Use `errors.Is` and `errors.As` to inspect it. The package emits no logs. Provider clients should redact sensitive information before logging errors, including the request URL in `http.Client.Do` errors.

## Development

Open this checkout in VS Code and choose **Dev Containers: Reopen in Container**. The devcontainer mounts the module at `/workspace` and includes Go 1.27.4 and golangci-lint 2.15.0. From `/workspace`, run the same checks used in CI.

```sh
CGO_ENABLED=1 go test -race -cover ./...
golangci-lint run
```

## License

[MIT License](LICENSE)
