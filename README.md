# httpretry

[![tag](https://img.shields.io/github/tag/talav/httpretry.svg)](https://github.com/talav/httpretry/tags)
[![Go Reference](https://pkg.go.dev/badge/github.com/talav/httpretry.svg)](https://pkg.go.dev/github.com/talav/httpretry)
[![CI](https://github.com/talav/httpretry/workflows/HTTP%20Retry%20CI/badge.svg)](https://github.com/talav/httpretry/actions)
[![codecov](https://codecov.io/gh/talav/httpretry/graph/badge.svg)](https://codecov.io/gh/talav/httpretry)
[![License](https://img.shields.io/github/license/talav/httpretry)](./LICENSE)

`github.com/talav/httpretry` adds retries and optional rate limiting to a standard Go HTTP client. It uses only the standard library.

```go
client := &http.Client{
    Transport: httpretry.Transport{},
    Timeout:   30 * time.Second,
}
```

Reuse the client. Configure transports, policies and their slices before the first request. The client timeout covers all attempts, waits and reading the final response. A request context can impose a shorter deadline.

## Retry settings

| Transport field | Default | Behavior |
| --- | --- | --- |
| `Base` | `http.DefaultTransport` | Sends each attempt |
| `MaxAttempts` | 3 | Includes the initial request. Set to 1 to disable retries. |
| `MinWait` | 100 ms | Lower bound for local backoff |
| `MaxWait` | 5 s | Maximum delay the retry loop will accept |
| `Policy` | `httpretry.DefaultPolicy{}` | Selects idempotent requests and retryable failures |
| `Backoff` | Exponential with jitter | Computes local delays |
| `Observer` | None | Receives scheduled retries |

Nonpositive attempt counts and waits select the defaults. If `MinWait` exceeds `MaxWait`, the latter wins. The default backoff samples the upper half of a doubling window. With the defaults, the first two waits are 100–200 ms and 200–400 ms.

A valid `Retry-After` in seconds or HTTP-date form replaces local backoff. Zero and past dates permit an immediate retry. If the requested wait exceeds `MaxWait`, the caller receives the response immediately. For example, `Retry-After: 60` with a five-second limit returns the original response without retrying. If any delay would reach or pass the request deadline, the caller receives the last response or error. Cancellation during a wait stops the retry and returns the context error.

## Choosing which requests to retry

The default policy permits GET, HEAD, OPTIONS, TRACE, PUT and DELETE. It retries HTTP 408, 429, 500, 502, 503 and 504, transient DNS failures, network timeouts while the request context is active, and interrupted connections. A request with a body always needs `GetBody` for a retry. One-shot streams are sent once.

For a client that should only retry reads on selected statuses, replace the lists.

```go
client.Transport = httpretry.Transport{
    Base:        client.Transport,
    MaxAttempts: 4,
    MinWait:     200 * time.Millisecond,
    MaxWait:     3 * time.Second,
    Policy: httpretry.DefaultPolicy{
        Methods:     []string{http.MethodGet, http.MethodHead},
        StatusCodes: []int{429, 502, 503, 504},
    },
}
```

A nil list keeps the defaults. An empty list disables that category. For example, `StatusCodes: []int{}` still allows retries on transient transport errors.

Only permit a POST when the provider guarantees that repeating the operation is safe. To scope that decision to one endpoint, embed `DefaultPolicy` and set `Transport.Policy` to `lookupPolicy{}`.

```go
type lookupPolicy struct {
    // DefaultPolicy handles ordinary HTTP methods, statuses and errors.
    httpretry.DefaultPolicy
}

func (p lookupPolicy) IsIdempotent(req *http.Request) bool {
    if req.Method == http.MethodPost {
        return req.URL.Scheme == "https" && req.URL.Host == "api.example.com" &&
            req.URL.EscapedPath() == "/v1/lookup"
    }
    return p.DefaultPolicy.IsIdempotent(req)
}
```

Use `http.NewRequestWithContext` with a `*bytes.Reader`, `*bytes.Buffer` or `*strings.Reader` to let Go supply `GetBody`. The transport never buffers a stream to make it replayable.

Override `RetryStatus(int) bool` or `RetryError(error) bool` to customize failure handling. A custom `Backoff` implements `Delay(attempt int, minWait, maxWait time.Duration) time.Duration`. The transport clamps local delays to the configured range. Implement `RetryScheduled(attempt, statusCode int, delay time.Duration)` to observe retries. The attempt number starts at one. Status zero indicates a transport error. The delay excludes any additional queueing at the base transport. These methods run synchronously and must be safe for concurrent use.

## Sharing a provider quota

Use one `*RateLimitTransport` per quota. Place it inside the retry transport so every attempt goes through the same limiter. For 120 evenly spaced requests per minute, allow one start every 500 ms.

```go
limit := &httpretry.RateLimitTransport{
    Base:         http.DefaultTransport,
    MinInterval:  time.Minute / 120,
    FallbackWait: time.Second,
}
client := &http.Client{
    Transport: httpretry.Transport{Base: limit},
    Timeout:   30 * time.Second,
}
```

A 429 delays future starts sharing the limiter, even when the current request has no retries left. Waiting callers recheck the cooldown before sending. A shorter cooldown cannot override a longer one. The limiter honors the full server delay independently of the retry loop's `MaxWait`. With no valid header it uses `FallbackWait`, which defaults to one second. A zero `MinInterval` disables proactive spacing and keeps shared cooldowns.

Use a single retry loop per HTTP request. When adopting this transport in a client that already retries 429 responses, remove or disable the client's retry loop. To keep the client's own retry loop, use `RateLimitTransport` alone.

## Responses and errors

The transport closes each discarded response before waiting. The caller owns the final body, including on 4xx and 5xx responses. After the transport returns, callers handle body read failures, incomplete pages and decoding errors.

`RoundTrip` returns the original error from the base transport or `GetBody`. Use `errors.Is` and `errors.As` to inspect it. The package emits no logs. Provider clients should redact sensitive information before logging errors, including the request URL in `http.Client.Do` errors.

## Development

Open this checkout in VS Code and choose **Dev Containers: Reopen in Container**. The devcontainer mounts the module at `/workspace` and includes Go 1.27.4 and golangci-lint 2.15.0. From `/workspace`, run the same checks used in CI.

```sh
CGO_ENABLED=1 go test -race -cover ./...
golangci-lint run
```

## License

[MIT License](LICENSE)
