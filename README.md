# httpretry

[![tag](https://img.shields.io/github/tag/talav/httpretry.svg)](https://github.com/talav/httpretry/tags)
[![Go Reference](https://pkg.go.dev/badge/github.com/talav/httpretry.svg)](https://pkg.go.dev/github.com/talav/httpretry)
[![CI](https://github.com/talav/httpretry/workflows/HTTP%20Retry%20CI/badge.svg)](https://github.com/talav/httpretry/actions)
[![codecov](https://codecov.io/gh/talav/httpretry/graph/badge.svg)](https://codecov.io/gh/talav/httpretry)
[![License](https://img.shields.io/github/license/talav/httpretry)](./LICENSE)

`github.com/talav/httpretry` retries transient failures through a standard Go HTTP client. It uses only the standard library.

```go
client := &http.Client{
    Transport: httpretry.Transport{},
    Timeout:   30 * time.Second,
}
```

The zero value retries HTTP 408, 429, 500, 502, 503 and 504, transient DNS failures, network timeouts while the request context is active, and interrupted connections. The client timeout covers all attempts, waits and reading the final response.

## Retry conditions

`ShouldRetry` receives either a response or a transport error. A custom condition replaces `httpretry.Default`. Use `Any` to extend the defaults with another status such as 529.

```go
client.Transport = httpretry.Transport{
    ShouldRetry: httpretry.Any(
        httpretry.Default,
        httpretry.StatusCodes(529),
    ),
}
```

For a provider that requires explicit permission, use `All` to require both a status and a header. This client retries transient network failures independently of the header.

```go
retryable := func(resp *http.Response, _ error) bool {
    return resp != nil && resp.Header.Get("X-Retryable") == "true"
}

client.Transport = httpretry.Transport{
    Methods: []string{http.MethodGet, http.MethodHead},
    ShouldRetry: httpretry.Any(
        httpretry.NetworkError,
        httpretry.All(httpretry.StatusCodes(500, 529), retryable),
    ),
}
```

To let a provider veto a retry, put the header check first. This keeps the default rules unless the server sends `X-Retryable: false`.

```go
allowed := func(resp *http.Response, _ error) bool {
    return resp == nil || resp.Header.Get("X-Retryable") != "false"
}

client.Transport = httpretry.Transport{
    ShouldRetry: httpretry.All(allowed, httpretry.Default),
}
```

Conditions run in order. `Any` stops at the first match. `All` stops at the first failure. With no conditions, `Any()` matches nothing and `All()` matches every result, including successful responses. A nil entry in either list counts as a failed match.

Configure the transport and its slices before sharing the client. Conditions must be safe for concurrent use. Leave the response and its body untouched.

## Retry settings

| Transport field | Default | Behavior |
| --- | --- | --- |
| `Base` | `http.DefaultTransport` | Sends each attempt |
| `MaxAttempts` | 3 | Includes the initial request. Set to 1 to disable retries. |
| `MinWait` | 100 ms | Lower bound for local backoff |
| `MaxWait` | 5 s | Maximum delay the retry loop will accept |
| `Methods` | GET, HEAD, OPTIONS, TRACE, PUT, DELETE | A non-nil slice replaces this list. An empty slice disables retries. |
| `ShouldRetry` | `httpretry.Default` | Evaluates the result of an eligible attempt |

Only include POST on a transport dedicated to operations that are safe to repeat. A request with a body always needs `GetBody` for a retry. `http.NewRequestWithContext` supplies it for a `*bytes.Reader`, `*bytes.Buffer` or `*strings.Reader`. One-shot streams are sent once.

The transport enforces method eligibility, body replayability, cancellation and attempt limits before calling `ShouldRetry`. For provider quotas, put a rate-limiting transport in `Base` so every attempt is paced. Avoid stacking multiple retry loops on the same request.

Nonpositive attempt counts and waits select the defaults. If `MinWait` exceeds `MaxWait`, the latter wins. The default backoff samples the upper half of a doubling window. With the defaults, the first two waits are 100–200 ms and 200–400 ms.

A valid `Retry-After` in seconds or HTTP-date form replaces local backoff. Zero and past dates permit an immediate retry. If the requested wait exceeds `MaxWait`, the caller receives the response immediately. For example, `Retry-After: 60` with a five-second limit returns the original response without retrying. If any delay would reach or pass the request deadline, the caller receives the last response or error. Cancellation during a wait stops the retry and returns the context error.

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
