# httpretry

`github.com/talav/httpretry` wraps an HTTP transport with automatic retries and uses only the Go standard library. Wrap the transport on an existing client before sending requests.

```go
client.Transport = httpretry.Transport{
    Base:        client.Transport,
    MaxAttempts: 4,
    MinWait:     200 * time.Millisecond,
    MaxWait:     3 * time.Second,
}
```

The zero value uses `http.DefaultTransport` and makes up to three attempts, including the original request. The default minimum backoff is 100 ms and the maximum wait is 5 s. Nonpositive settings use their defaults.

GET, HEAD, OPTIONS, TRACE, PUT, and DELETE are eligible for retry after a network error, HTTP 429, or HTTP 500–599. A request with a body needs `GetBody` to supply a fresh reader for each retry. A streaming request without `GetBody` is sent once.

The backoff window doubles between attempts, with jitter up to `MaxWait`. A valid `Retry-After` in seconds or HTTP-date form sets the delay directly, capped at `MaxWait`. Cancellation and deadlines interrupt the wait. The transport closes each discarded response body and returns the final response with its body open.

## Errors

`RoundTrip` returns error messages that omit the URL and query string. Use `errors.Is` or `errors.As` to inspect the final cause. An explicitly retrieved cause can contain details supplied by the base transport or `GetBody`.

`http.Client.Do` wraps errors in its own `*url.Error`, whose message includes the request URL and query string. The transport has no control over that outer message.

## Development

Open this checkout in VS Code and choose **Dev Containers: Reopen in Container**. The devcontainer mounts the module at `/workspace` and includes Go 1.27.4 and golangci-lint 2.15.0. From `/workspace`, run the same checks used in CI.

```sh
CGO_ENABLED=1 go test -race -cover ./...
golangci-lint run
```

## License

[MIT License](LICENSE)
