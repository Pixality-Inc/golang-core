# http_client

HTTP client based on [fasthttp](https://github.com/valyala/fasthttp).

## Quick Start

```go
import (
    "context"
    "time"
    
    "github.com/pixality-inc/golang-core/http_client"
    "github.com/pixality-inc/golang-core/logger"
)

// create config
config := &http_client.ConfigYaml{
    BaseUrlValue: "https://api.example.com",
    TimeoutValue: 30 * time.Second,
}

// create client
log := logger.NewLoggableImplWithService("my-service")
client, err := http_client.NewClientImpl(log, config)
if err != nil {
    panic(err)
}

// make request
resp, err := client.Get(context.Background(), "/users",
    http_client.WithQueryParam("limit", "10"),
)
```

## Configuration

### Basic Configuration

```go
config := &http_client.ConfigYaml{
    BaseUrlValue:            "https://api.example.com",
    TimeoutValue:            30 * time.Second,
    InsecureSkipVerifyValue: false,
    UseRequestIdValue:       true,
}
```

### Advanced Configuration

```go
import (
    "time"
    
    "github.com/pixality-inc/golang-core/http_client"
    "github.com/pixality-inc/golang-core/retry"
)

config := &http_client.ConfigYaml{
    // basic settings
    BaseUrlValue:    "https://api.example.com",
    TimeoutValue:    30 * time.Second,
    NameValue:       "my-api-client",
    
    // connection pool settings
    MaxConnsPerHostValue:     512,
    MaxIdleConnDurationValue: 90 * time.Second,
    ReadTimeoutValue:         30 * time.Second,
    WriteTimeoutValue:        30 * time.Second,
    MaxConnWaitTimeoutValue:  5 * time.Second,
    
    // base headers for all requests
    BaseHeadersValue: http_client.Headers{
        "User-Agent": []string{"my-service/1.0"},
        "Accept":     []string{"application/json"},
    },
    
    // retry policy
    RetryPolicyValue: &retry.ConfigYaml{
        MaxAttemptsValue:        3,
        InitialIntervalValue:    100 * time.Millisecond,
        BackoffCoefficientValue: 2.0,
        MaxIntervalValue:        5 * time.Second,
    },
}
```

### TLS Configuration

For secure connections with custom TLS settings:

```go
config := &http_client.ConfigYaml{
    BaseUrlValue: "https://api.example.com",
    TimeoutValue: 30 * time.Second,
    
    // tls version constraints
    TLSMinVersionValue: http_client.TLSVersion12,
    TLSMaxVersionValue: http_client.TLSVersion13,
    
    // custom root ca certificate
    TLSRootCAFileValue: "/path/to/ca-cert.pem",
    
    // server name indication (sni)
    TLSServerNameValue: "api.example.com",
}
```

### Mutual TLS (mTLS) Configuration

For client certificate authentication:

```go
config := &http_client.ConfigYaml{
    BaseUrlValue: "https://api.example.com",
    TimeoutValue: 30 * time.Second,
    
    // client certificate and key for mtls
    TLSClientCertFileValue: "/path/to/client-cert.pem",
    TLSClientKeyFileValue:  "/path/to/client-key.pem",
    
    // optionally specify custom root ca
    TLSRootCAFileValue: "/path/to/ca-cert.pem",
}
```

### Circuit Breaker Configuration

The HTTP client supports circuit breaker pattern to protect against cascading failures:

```go
import (
    "github.com/pixality-inc/golang-core/circuit_breaker"
    "github.com/pixality-inc/golang-core/http_client"
)

// option 1: circuit breaker from config (automatic creation)
config := &http_client.ConfigYaml{
    BaseUrlValue: "https://api.example.com",
    TimeoutValue: 30 * time.Second,
    CircuitBreakerValue: &circuit_breaker.ConfigYaml{
        EnabledValue:             true,
        NameValue:                "api-client",
        ConsecutiveFailuresValue: 5,  // open after 5 consecutive failures
        TimeoutValue:             60 * time.Second,  // try again after 60s
    },
}

log := logger.NewLoggableImplWithService("my-service")
client, err := http_client.NewClientImpl(log, config)  // cb will be created from config
```

```go
// option 2: custom circuit breaker via option
cb := circuit_breaker.New(&circuit_breaker.ConfigYaml{
    EnabledValue:             true,
    NameValue:                "custom-cb",
    ConsecutiveFailuresValue: 3,
}, nil)

client, err := http_client.NewClientImpl(
    log, 
    config, 
    http_client.WithCircuitBreaker(cb),
)
```

The circuit breaker automatically filters HTTP-specific errors:
- 4xx errors (client errors) - ignored, won't trigger circuit breaker
- 5xx errors (server errors) - counted as failures
- Network errors (timeout, connection refused) - counted as failures
- Context cancellation - ignored, won't trigger circuit breaker

### Configuration Options

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `BaseUrl` | string | "" | Base URL for all requests |
| `Timeout` | duration | 0 | Request timeout |
| `Name` | string | "http_client" | Client name for logs |
| `InsecureSkipVerify` | bool | false | Skip TLS verification |
| `UseRequestId` | bool | false | Include X-Request-Id header from context |
| `MaxConnsPerHost` | int | 512 | Max connections per host |
| `MaxIdleConnDuration` | duration | 90s | Idle connection lifetime |
| `ReadTimeout` | duration | Timeout | Read timeout (uses Timeout if 0) |
| `WriteTimeout` | duration | Timeout | Write timeout (uses Timeout if 0) |
| `MaxConnWaitTimeout` | duration | 0 | Max time to wait for connection |
| `BaseHeaders` | Headers | nil | Headers for all requests |
| `RetryPolicy` | retry.Policy | nil | Retry configuration |
| `CircuitBreaker` | circuit_breaker.Config | nil | Circuit breaker configuration |
| `StreamResponseBody` | bool | false | Read the fasthttp response as a stream internally. `Do` still buffers the body. |
| `MaxResponseBodySize` | int | 0 | Maximum buffered body size in bytes for `Do` and error responses from `GetStream`. Zero means unlimited. |
| `TLSMinVersion` | uint16 | 0 | Minimum TLS version (use TLSVersion* constants) |
| `TLSMaxVersion` | uint16 | 0 | Maximum TLS version (use TLSVersion* constants) |
| `TLSServerName` | string | "" | Server name for SNI |
| `TLSRootCAFile` | string | "" | Path to root CA certificate file |
| `TLSClientCertFile` | string | "" | Path to client certificate file (for mTLS) |
| `TLSClientKeyFile` | string | "" | Path to client key file (for mTLS) |

## Usage Examples

### GET Request

```go
// simple GET
resp, err := client.Get(ctx, "/users")

// with query parameters
resp, err := client.Get(ctx, "/users",
    http_client.WithQueryParam("limit", "10"),
    http_client.WithQueryParam("offset", "20"),
)

// with multiple params
resp, err := client.Get(ctx, "/users",
    http_client.WithQueryParams(http_client.QueryParams{
        "limit":  "10",
        "offset": "20",
        "sort":   "name",
    }),
)

// with headers
resp, err := client.Get(ctx, "/protected",
    http_client.WithHeader("Authorization", "Bearer "+token),
)
```

### POST Request

```go
// with raw body
resp, err := client.Post(ctx, "/users",
    http_client.WithBody([]byte(`{"name":"John"}`)),
)

// with JSON body (automatic marshaling)
type User struct {
    Name string `json:"name"`
    Age  int    `json:"age"`
}

resp, err := client.Post(ctx, "/users",
    http_client.WithJsonBody(User{Name: "John", Age: 30}),
)

// with headers
resp, err := client.Post(ctx, "/users",
    http_client.WithJsonBody(user),
    http_client.WithHeader("Authorization", "Bearer "+token),
    http_client.WithHeader("X-Idempotency-Key", uuid),
)
```

### PUT, PATCH, DELETE

```go
// PUT
resp, err := client.Put(ctx, "/users/123",
    http_client.WithJsonBody(updatedUser),
)

// PATCH
resp, err := client.Patch(ctx, "/users/123",
    http_client.WithBody([]byte(`{"name":"Jane"}`)),
)

// DELETE
resp, err := client.Delete(ctx, "/users/123")
```

### Multipart Form Data

#### Standard Usage (Recommended)

```go
// create form data
formData := http_client.NewFormDataImpl()
formData.AddField("name", "photo.jpg")
formData.AddField("description", "My photo")
formData.AddFile("file", "photo.jpg", "image/jpeg", fileReader)

// upload via http_client
resp, err := client.Post(ctx, "/upload",
    http_client.WithFormData(formData),
)
```

#### Advanced Usage with swagger-generated clients

If using swagger-generated clients that require direct body/contentType access:

```go
// create form data
formData := http_client.NewFormDataImpl()
formData.AddFile("file", "photo.jpg", "image/jpeg", fileReader)

// build to get body and content type
body, contentType, err := formData.Build()
if err != nil {
    return err
}

// use with swagger-generated client
response, err := swaggerClient.UploadWithBodyWithResponse(
    ctx,
    params,
    contentType,  // from Build()
    body,         // from Build()
)
```

### Custom HTTP Methods

```go

// any custom method
resp, err := client.Do(ctx, "CUSTOM", "/endpoint",
    http_client.WithBody(data),
)
```

### Combining Options

```go
resp, err := client.Post(ctx, "/api/users",
    http_client.WithJsonBody(user),
    http_client.WithHeader("Authorization", "Bearer "+token),
    http_client.WithHeader("X-Request-ID", requestID),
    http_client.WithQueryParam("notify", "true"),
)
```

### Streaming Requests

`DoStream` sends a request of any method (a `POST` with a body included) and returns the response
body as an `io.ReadCloser` that is read while the server still writes it, for example server sent
events:

```go
resp, err := client.DoStream(ctx, http.MethodPost, "/v1/responses",
    http_client.WithBody(body),
    http_client.WithHeader("Authorization", "Bearer "+key),
)
if err != nil {
    return err
}
defer resp.GetBody().Close()

// the status is not checked by the client: 4xx and 5xx responses come back with their body
fmt.Println(resp.GetStatusCode())
```

- The response is returned for every status code, unlike `GetStream`, which turns a non-2xx status
  into an error.
- `Timeout` bounds waiting for the response headers. Connecting and the TLS handshake are bounded
  by `StreamConnectTimeout` (30s), or by `Timeout` when it is shorter: a header timeout of minutes
  for a slow server does not keep a request on a host that does not accept the connection. The body
  has no deadline: it ends when the server finishes it or when `ctx` is canceled, which aborts the
  request and closes the connection.
- There are no retries and no circuit breaker: a stream can not be replayed.
- The request goes through a `net/http` client built from the same config (TLS, base URL, base
  headers, request id, redirects, connection limits); fasthttp can not bound the headers alone or
  abort a request in flight.

## Converting HTTP messages

`ToFastHTTPRequest` resets a reusable `FastHTTPRequest` and attaches the original
`net/http` request body. Writing or resetting the request closes that body.
The caller manages cancellation and deadlines. Set `DisablePathNormalizing`
on the client for signed paths and `OPTIONS *`. The adapter also preserves
escaped paths and repeated slashes in redirect targets used by `DoRedirects`.

```go
var dst http_client.FastHTTPRequest
http_client.ToFastHTTPRequest(src, &dst)
defer dst.Reset()

client := fasthttp.Client{DisablePathNormalizing: true}
defer client.CloseIdleConnections()
var resp fasthttp.Response
err := client.Do(&dst.Request, &resp)
```

Use `dst.Host()` and `dst.RequestURI()` to inspect the dial host and target.
The embedded `dst.Request.RequestURI()` can reset the scheme and dial address
in fasthttp. Pass `&dst.Request` directly to the client for sending.
The default `Host` follows redirects. A `Host` that differs from the URL host
stays fixed without changing the address used to connect.

`ToHTTPResponse(src, req)` copies a buffered fasthttp response into a
`*http.Response`. You can release the source immediately. The function returns
`nil` for a streaming response and leaves its body untouched. Use `DoStream`
when the response must remain a stream.

## Request Options

All request options can be combined in any order:

| Option | Description |
|--------|-------------|
| `WithBody([]byte)` | Set raw request body |
| `WithJsonBody(any)` | Set JSON-encoded body (automatic marshal) |
| `WithFormData(FormDataInterface)` | Set multipart form data |
| `WithHeader(key, value)` | Add single header |
| `WithHeaders(Headers)` | Add multiple headers |
| `WithQueryParam(key, value)` | Add single query parameter |
| `WithQueryParams(QueryParams)` | Add multiple query parameters |

## Response Handling

### Standard Response

```go
type Response struct {
    StatusCode int
    Headers    Headers
    Body       []byte
}

resp, err := client.Get(ctx, "/users")
if err != nil {
    // handle error
}

fmt.Println(resp.StatusCode)
fmt.Println(string(resp.Body))
fmt.Println(resp.Headers["Content-Type"])
```

### Typed Response

```go
type User struct {
    ID   int    `json:"id"`
    Name string `json:"name"`
}

resp, err := client.Get(ctx, "/users/123")
if err != nil {
    return err
}

typed, err := http_client.AsJson(resp, User{})
if err != nil {
    return err
}

fmt.Println(typed.Entity.Name)
```


## FAQ

### When should I use `Build()` method?

The `Build()` method is needed in **specific cases** when working with external libraries that require direct access to form data body and content type:

**Use `WithFormData()` (recommended):**
```go
// when using http_client directly
resp, err := client.Post(ctx, "/upload",
    http_client.WithFormData(formData),
)
```

**Use `Build()` (for swagger/external clients):**
```go
// when using swagger-generated or other external clients
// that expect (contentType, body) parameters
body, contentType, err := formData.Build()
response, err := externalClient.UploadWithBody(ctx, contentType, body)
```

### How timeouts and context work

`Do` sets the fasthttp request timeout to `Config.Timeout()`. It checks the
context before and after buffering the response. `GetStream` also checks the
context when buffering an error response. Cancellation returns `ctx.Err()`
once the current read finishes. It cannot interrupt a blocked fasthttp read.
When the network read times out, `Do` returns `fasthttp.ErrTimeout` in both
buffering modes.

Successful `GetStream` responses can exceed `MaxResponseBodySize` because
the caller reads the body directly. Close the body even for a 204 response.
The downloader uses the same limit for `Download`. Its default of zero allows
any size, so configure an explicit limit when buffering untrusted downloads.

### How retries work

Only the core retry policy retries requests. The client disables fasthttp's
internal retries, so `MaxAttempts` includes the first attempt. Without an
enabled policy the client makes a single attempt. Redirects can add HTTP
requests within an attempt.

`GetStream` and the downloader's `DownloadStream` use the retry policy for
network failures while opening the stream. Once the response headers arrive,
HTTP status errors and body read errors are returned without another request.

#### Buffered requests with `Do`

- `ShouldRetry` retries on 5xx and 429 status codes
- `ShouldRetry` does not retry on 4xx status codes except 429
- The client retries refused connections and timeouts during dialing, TLS handshakes and reads.
- A broken pipe or connection reset while writing a request can trigger a retry within the same attempt budget.
- A premature EOF in the response headers or body can trigger a retry. Malformed chunk syntax alone does not trigger a retry.
- The client discards any partial body on `fasthttp.ErrBodyTooLarge` and does not retry.
- With no status code, `ShouldRetry` retries most errors except context cancellation and deadline expiration.

#### Idempotency

By default the client only retries **idempotent** requests, i.e. methods that are safe to repeat (`GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`, `TRACE`). Non-idempotent requests (`POST`, `PATCH`) are **not** retried, so a request whose first attempt may already have reached the server (for example creating a resource) is not sent twice.

To retry non-idempotent requests as well, enable the option on the retry policy. The method check runs before the per-attempt `ShouldRetry` check. It can be set in any of these ways:

```go
// programmatically
config.RetryPolicyValue = &retry.ConfigYaml{
    RetryNonIdempotentValue: true,
}

// or when building a policy
retry.NewPolicy(retry.WithRetryNonIdempotent(true))
```

```yaml
# via YAML config
retry_policy:
  retry_non_idempotent: true
```

```bash
# via environment variable (RETRY_POLICY env-prefix + field env name)
RETRY_POLICY_RETRY_NON_IDEMPOTENT=true
```

For more specific retry rules `retry.DoWithCondition` can be combined with custom logic instead of relying only on `ShouldRetry`.

**Why does `Build()` exist?**

Swagger-generated clients (e.g. `oapi-codegen`) create methods like:
```go
UploadWithBodyWithResponse(ctx, params, contentType string, body io.Reader)
```

They require passing `contentType` and `body` separately instead of accepting a FormData object. The `Build()` method extracts these values for passing to such clients.
