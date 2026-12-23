package http_client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/pixality-inc/golang-core/circuit_breaker"
	http2 "github.com/pixality-inc/golang-core/http"
	"github.com/pixality-inc/golang-core/json"
	"github.com/pixality-inc/golang-core/logger"
	"github.com/pixality-inc/golang-core/retry"
	"github.com/pixality-inc/golang-core/timetrack"
)

var (
	ErrNotFound            = errors.New("not found")
	ErrBadRequest          = errors.New("bad request")
	ErrNon200HttpCode      = errors.New("non-200 http status code")
	ErrInvalidFormDataType = errors.New("invalid form data type")
	ErrTLSConfig           = errors.New("failed to configure tls")
	ErrBothFormDataAndBody = errors.New("both form data and body provided")
)

const maxRedirectsCount = 20

//go:generate mockgen -destination mocks/http_client_gen.go -source http_client.go
type Client interface {
	Get(ctx context.Context, uri string, opts ...RequestOption) (Response, error)
	Post(ctx context.Context, uri string, opts ...RequestOption) (Response, error)
	Put(ctx context.Context, uri string, opts ...RequestOption) (Response, error)
	Patch(ctx context.Context, uri string, opts ...RequestOption) (Response, error)
	Delete(ctx context.Context, uri string, opts ...RequestOption) (Response, error)
	Head(ctx context.Context, uri string, opts ...RequestOption) (Response, error)
	Options(ctx context.Context, uri string, opts ...RequestOption) (Response, error)

	Do(ctx context.Context, method, uri string, opts ...RequestOption) (Response, error)

	GetStream(ctx context.Context, uri string, opts ...RequestOption) (StreamResponse, error)
	DoStream(ctx context.Context, method, uri string, opts ...RequestOption) (StreamResponse, error)
}

type ClientImpl struct {
	log            logger.Loggable
	config         Config
	client         *fasthttp.Client
	hosts          *hostRegistry
	streamClient   *http.Client
	retryPolicy    retry.Policy
	circuitBreaker circuit_breaker.CircuitBreaker
}

func NewClientImpl(
	log logger.Loggable,
	config Config,
	opts ...Option,
) (*ClientImpl, error) {
	clientConfig := applyClientOptions(opts...)

	// priority: option > default from config
	var circuitBreaker circuit_breaker.CircuitBreaker

	switch {
	case clientConfig.CircuitBreaker != nil:
		circuitBreaker = clientConfig.CircuitBreaker
	case config.CircuitBreaker() != nil:
		circuitBreaker = NewCircuitBreaker(config.CircuitBreaker(), nil)
	}

	client := &fasthttp.Client{
		Name:                     config.Name(),
		Transport:                responseTransport{stream: config.StreamResponseBody(), followRedirects: config.FollowRedirects},
		MaxConnsPerHost:          config.MaxConnsPerHost(),
		MaxIdleConnDuration:      config.MaxIdleConnDuration(),
		MaxConnWaitTimeout:       config.MaxConnWaitTimeout(),
		MaxConnDuration:          config.MaxConnDuration(),
		ReadBufferSize:           config.ReadBufferSize(),
		WriteBufferSize:          config.WriteBufferSize(),
		MaxResponseBodySize:      config.MaxResponseBodySize(),
		NoDefaultUserAgentHeader: false,
		DisablePathNormalizing:   false,
	}

	client.DialDualStack = clientConfig.ProxyFromEnvironment
	hosts := &hostRegistry{}
	client.ConfigureClient = func(host *fasthttp.HostClient) error {
		if transport, ok := host.Transport.(responseTransport); ok && host.MaxConnWaitTimeout > 0 {
			limit := host.MaxConns
			if limit <= 0 {
				limit = fasthttp.DefaultMaxConnsPerHost
			}
			transport.slots = make(chan struct{}, limit)
			transport.waitTimeout = host.MaxConnWaitTimeout
			host.MaxConnWaitTimeout = 0
			host.Transport = transport
		}

		if err := configureDial(host, clientConfig.ProxyFromEnvironment); err != nil {
			return err
		}
		hosts.add(host)

		return nil
	}

	// Choose one retry mechanism for the lifetime of the client.
	policy := snapshotRetryPolicy(config.RetryPolicy())
	if policy != nil {
		client.MaxIdemponentCallAttempts = 1
	} else {
		// Preserve fasthttp v1.70's methods and shared timeout.
		client.RetryIfErr = func(req *fasthttp.Request, _ int, _ error) (resetTimeout, retryRequest bool) {
			return false, req.Header.IsGet() || req.Header.IsHead() || req.Header.IsPut()
		}
	}

	if readTimeout := config.ReadTimeout(); readTimeout > 0 {
		client.ReadTimeout = readTimeout
	}

	if writeTimeout := config.WriteTimeout(); writeTimeout > 0 {
		client.WriteTimeout = writeTimeout
	}

	tlsConfig, err := configureTLS(config)
	if err != nil {
		return nil, err
	}

	client.TLSConfig = tlsConfig

	return &ClientImpl{
		log:            log,
		config:         config,
		client:         client,
		hosts:          hosts,
		streamClient:   newStreamClient(config, tlsConfig, streamConnectTimeout(config.Timeout())),
		retryPolicy:    policy,
		circuitBreaker: circuitBreaker,
	}, nil
}

// Decode chunks through BodyStream even in buffered mode. On a truncated
// chunk, fasthttp's buffered decoder can include the trailing CR in the body.
type responseTransport struct {
	slots           hostSlots
	waitTimeout     time.Duration
	stream          bool
	followRedirects func() bool
}

func (t responseTransport) RoundTrip(
	client *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response,
) (bool, error) {
	if call, ok := req.UserValue(sdkContextKey{}).(*sdkRequest); ok {
		// the SDK and the native client have independent retry and redirect rules
		return false, call.roundTrip(client, req, resp)
	}

	var deadline time.Time
	budget, hasBudget := req.UserValue(nativeDeadlineKey{}).(*nativeBudget)
	if hasBudget {
		if budget.deadline.IsZero() {
			budget.deadline = phaseDeadline(time.Time{}, budget.timeout)
		}
		deadline = budget.deadline
	}
	retry, err := t.nativeResponse(client, req, resp, deadline)
	if hasBudget && err == nil && fasthttp.StatusCodeIsRedirect(resp.StatusCode()) {
		// fasthttp shares one timeout across retries and starts a new one per redirect
		budget.deadline = time.Time{}
	}

	return retry, err
}

func (t responseTransport) nativeResponse(client *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) (bool, error) {
	if resp.StreamBody {
		// GetStream owns the body as soon as the headers arrive.
		return nativeRoundTrip(client, req, resp, deadline)
	}

	resp.StreamBody = true
	canRetry, err := nativeRoundTrip(client, req, resp, deadline)
	resp.StreamBody = false // fasthttp preserves this flag across attempts and redirects.
	if err != nil || !resp.IsBodyStream() {
		return canRetry, err
	}

	var missingLocation, follow bool
	if fasthttp.StatusCodeIsRedirect(resp.StatusCode()) && t.followRedirects() {
		location := resp.Header.Peek("Location")
		missingLocation = len(location) == 0
		follow = !missingLocation && !fasthttp.HasNonHTTPSchemeWithoutAuthority(location)
	}

	retryBody := !t.stream || resp.Header.ContentLength() >= 0
	// DoRedirects closes the stream on a missing Location, so preserve that
	// response here even when other unknown-length bodies are read later.
	if !retryBody && !missingLocation {
		return false, nil
	}

	body, err := readResponseBody(resp, client.MaxResponseBodySize)
	// Close oversized streams here so DoRedirects cannot try to drain them.
	resp.ResetBody()
	if errors.Is(err, fasthttp.ErrBodyTooLarge) {
		switch {
		case follow:
			return false, nil
		case missingLocation:
			return false, errors.Join(fasthttp.ErrMissingLocation, err)
		default:
			return false, err
		}
	}

	resp.SwapBody(body)

	return err != nil && retryBody, err
}

func snapshotRetryPolicy(policy retry.Policy) retry.Policy {
	if policy == nil || !policy.Enabled() {
		return nil
	}

	return &retry.PolicyImpl{
		EnabledValue:            true,
		MaxAttemptsValue:        policy.MaxAttempts(),
		InitialIntervalValue:    policy.InitialInterval(),
		BackoffCoefficientValue: policy.BackoffCoefficient(),
		MaxIntervalValue:        policy.MaxInterval(),
		RetryNonIdempotentValue: policy.RetryNonIdempotent(),
	}
}

func hasTLSConfig(config Config) bool {
	return config.InsecureSkipVerify() ||
		config.TLSMinVersion() != 0 ||
		config.TLSMaxVersion() != 0 ||
		config.TLSServerName() != "" ||
		config.TLSRootCAFile() != "" ||
		config.TLSClientCertFile() != "" ||
		config.TLSClientKeyFile() != ""
}

func configureTLS(config Config) (*tls.Config, error) {
	if !hasTLSConfig(config) {
		return nil, nil
	}

	tlsConfig := &tls.Config{
		InsecureSkipVerify: config.InsecureSkipVerify(), // nolint:gosec
	}

	if config.TLSMinVersion() != 0 {
		tlsConfig.MinVersion = config.TLSMinVersion()
	}

	if config.TLSMaxVersion() != 0 {
		tlsConfig.MaxVersion = config.TLSMaxVersion()
	}

	if config.TLSServerName() != "" {
		tlsConfig.ServerName = config.TLSServerName()
	}

	if err := loadRootCA(config, tlsConfig); err != nil {
		return nil, err
	}

	if err := loadClientCertificate(config, tlsConfig); err != nil {
		return nil, err
	}

	return tlsConfig, nil
}

func loadRootCA(config Config, tlsConfig *tls.Config) error {
	if config.TLSRootCAFile() == "" {
		return nil
	}

	caCert, err := os.ReadFile(config.TLSRootCAFile())
	if err != nil {
		return fmt.Errorf("%w: failed to read root ca file: %w", ErrTLSConfig, err)
	}

	caCertPool := x509.NewCertPool()
	if !caCertPool.AppendCertsFromPEM(caCert) {
		return fmt.Errorf("%w: failed to parse root ca certificate", ErrTLSConfig)
	}

	tlsConfig.RootCAs = caCertPool

	return nil
}

func loadClientCertificate(config Config, tlsConfig *tls.Config) error {
	if config.TLSClientCertFile() == "" || config.TLSClientKeyFile() == "" {
		return nil
	}

	cert, err := tls.LoadX509KeyPair(config.TLSClientCertFile(), config.TLSClientKeyFile())
	if err != nil {
		return fmt.Errorf("%w: failed to load client certificate: %w", ErrTLSConfig, err)
	}

	tlsConfig.Certificates = []tls.Certificate{cert}

	return nil
}

func (c *ClientImpl) Get(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodGet, uri, opts...)
}

func (c *ClientImpl) Post(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodPost, uri, opts...)
}

func (c *ClientImpl) Put(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodPut, uri, opts...)
}

func (c *ClientImpl) Patch(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodPatch, uri, opts...)
}

func (c *ClientImpl) Delete(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodDelete, uri, opts...)
}

func (c *ClientImpl) Head(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodHead, uri, opts...)
}

func (c *ClientImpl) Options(ctx context.Context, uri string, opts ...RequestOption) (Response, error) {
	return c.Do(ctx, http.MethodOptions, uri, opts...)
}

func (c *ClientImpl) Do(ctx context.Context, method, uri string, opts ...RequestOption) (Response, error) {
	cfg := applyOptions(opts...)

	executeRequest := func() (Response, error) {
		if c.retryPolicy != nil && retry.ShouldRetryMethod(method, c.retryPolicy) {
			return retry.DoWithCondition(
				ctx,
				c.retryPolicy,
				c.log,
				func() (Response, error) {
					return c.performRequest(ctx, method, uri, cfg)
				},
				c.shouldRetryResponse,
			)
		}

		return c.performRequest(ctx, method, uri, cfg)
	}

	if c.circuitBreaker != nil {
		var response Response

		err := circuit_breaker.Execute(c.circuitBreaker, func() error {
			var execErr error

			response, execErr = executeRequest()

			return execErr
		})

		return response, err
	}

	return executeRequest()
}

func (c *ClientImpl) GetStream(ctx context.Context, uri string, opts ...RequestOption) (StreamResponse, error) {
	cfg := applyOptions(opts...)
	requestTimeTracker := timetrack.New(ctx)
	url := c.makeUrl(uri)

	// Only opening the stream is retryable. Once headers arrive, the response
	// belongs to this attempt, including any error while reading its body.
	body, err := retry.DoWithCondition(ctx, c.retryPolicy, c.log,
		func() (*fasthttpStreamCloser, error) {
			return c.openStream(ctx, url, cfg)
		},
		func(_ *fasthttpStreamCloser, err error) bool {
			return err != nil && isRetryableNetworkError(err)
		},
	)
	if err != nil {
		return nil, err
	}

	resp := body.resp
	statusCode := resp.StatusCode()
	if statusCode < 200 || statusCode > 299 {
		response, readErr := bufferedResponse(resp, c.client.MaxResponseBodySize)
		readErr = normalizeReadError(readErr)
		_ = body.Close()

		if err := ctx.Err(); err != nil {
			return nil, err
		}

		c.logStreamRequest(ctx, fasthttp.MethodGet, url, statusCode, response.Headers, readErr, requestTimeTracker)
		_, statusErr := c.handleStatusCode(response)
		if readErr != nil {
			return nil, errors.Join(statusErr, readErr)
		}

		return nil, statusErr
	}

	headers := Headers(responseHeaders(&resp.Header))
	c.logStreamRequest(ctx, fasthttp.MethodGet, url, statusCode, headers, nil, requestTimeTracker)

	return &StreamResponseImpl{
		StatusCode: statusCode,
		Headers:    headers,
		Body:       body,
	}, nil
}

func (c *ClientImpl) shouldRetryResponse(response Response, err error) bool {
	if errors.Is(err, fasthttp.ErrBodyTooLarge) {
		return false
	}

	if response == nil {
		return retry.ShouldRetry(0, err)
	}

	status := response.GetStatusCode()
	if fasthttp.StatusCodeIsRedirect(status) && c.config.FollowRedirects() {
		// Reading the intermediate response can fail before the next hop.
		location := http.Header(response.GetHeaders()).Get("Location")

		return location != "" && !fasthttp.HasNonHTTPSchemeWithoutAuthority([]byte(location)) && isRetryableNetworkError(err)
	}

	if err == nil || status < 200 || status >= 300 {
		return retry.ShouldRetry(status, err)
	}

	// fasthttp defaults to 200 even if the request failed before receiving headers.
	// Retry only recognized network failures in that case.
	return isRetryableNetworkError(err)
}

func isRetryableNetworkError(err error) bool {
	opErr, networkError := errors.AsType[*net.OpError](err)
	if networkError && opErr.Op == "write" && (errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
		return true
	}

	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, fasthttp.ErrDialTimeout) ||
		errors.Is(err, fasthttp.ErrTLSHandshakeTimeout) ||
		errors.Is(err, fasthttp.ErrConnectionClosed) || errors.Is(err, syscall.ECONNREFUSED) ||
		(networkError && opErr.Op == "read")
}

func (c *ClientImpl) openStream(ctx context.Context, url string, cfg *RequestConfig) (*fasthttpStreamCloser, error) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()

	resp.StreamBody = true

	req.SetRequestURI(url)
	req.Header.SetMethod(fasthttp.MethodGet)

	if err := c.applyRequestConfig(ctx, req, cfg); err != nil {
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		return nil, err
	}

	var err error

	if c.config.FollowRedirects() {
		err = c.client.DoRedirects(req, resp, maxRedirectsCount)
	} else {
		err = c.client.Do(req, resp)
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}

	if err != nil {
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		return nil, err
	}

	reader := resp.BodyStream()
	if reader == nil {
		reader = http.NoBody
	}

	return &fasthttpStreamCloser{
		reader: reader,
		req:    req,
		resp:   resp,
	}, nil
}

func (c *ClientImpl) logStreamRequest(
	ctx context.Context,
	method string,
	url string,
	statusCode int,
	headers Headers,
	err error,
	tracker *timetrack.TimeTracker,
) {
	tracker.Finish()

	log := c.log.GetLogger(ctx)

	fields := map[string]any{
		"logger":         c.config.Name(),
		"method":         method,
		"url":            url,
		"stream":         true,
		"success":        err == nil && statusCode >= 200 && statusCode < 300,
		"execution_time": tracker.Duration().Milliseconds(),
	}

	if statusCode != 0 {
		fields["status_code"] = statusCode
	}

	if headers != nil {
		if value, ok := headers["Content-Type"]; ok {
			fields["content_type"] = strings.Join(value, ",")
		}
	}

	log = log.WithFields(fields)

	switch {
	case err != nil:
		log.WithError(err).Error(url)
	case statusCode < 200 || statusCode >= 300:
		log.Warn(url)
	default:
		log.Debug(url)
	}
}

func (c *ClientImpl) makeUrl(uri string) string {
	baseUrl := c.config.BaseUrl()
	if baseUrl == "" {
		return uri
	}

	return baseUrl + uri
}

func AsJson[OUT any](response Response, defaultValue OUT) (TypedResponse[OUT], error) {
	typedResponse := &TypedResponseImpl[OUT]{
		StatusCode: response.GetStatusCode(),
		Headers:    response.GetHeaders(),
		Body:       response.GetBody(),
		Entity:     defaultValue,
	}

	if err := json.Unmarshal(response.GetBody(), &typedResponse.Entity); err != nil {
		return nil, err
	}

	return typedResponse, nil
}

func (c *ClientImpl) applyRequestConfig(ctx context.Context, req *fasthttp.Request, cfg *RequestConfig) error {
	if c.config.UseRequestId() {
		if requestId, ok := ctx.Value(http2.RequestIdValueKey).(string); ok && requestId != "" {
			req.Header.Set("X-Request-Id", requestId)
		}
	}

	for headerKey, headerValues := range c.config.BaseHeaders() {
		for _, headerValue := range headerValues {
			req.Header.Add(headerKey, headerValue)
		}
	}

	for headerKey, headerValues := range cfg.Headers {
		for _, headerValue := range headerValues {
			req.Header.Add(headerKey, headerValue)
		}
	}

	if len(cfg.QueryParams) > 0 {
		args := req.URI().QueryArgs()
		for key, value := range cfg.QueryParams {
			args.Add(key, value)
		}
	}

	if cfg.FormData != nil && len(cfg.Body) > 0 {
		return ErrBothFormDataAndBody
	}

	if cfg.FormData != nil {
		formData, ok := cfg.FormData.(*FormDataImpl)
		if !ok {
			return ErrInvalidFormDataType
		}

		body, contentType, err := formData.build()
		if err != nil {
			return err
		}

		req.SetBody(body.Bytes())
		req.Header.SetContentType(contentType)
	} else if len(cfg.Body) > 0 {
		req.SetBody(cfg.Body)

		if len(req.Header.ContentType()) == 0 {
			req.Header.SetContentType("application/json")
		}
	}

	return nil
}

func normalizeReadError(err error) error {
	if err == nil {
		return nil
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "read" && op.Timeout() {
		return fasthttp.ErrTimeout
	}
	// fasthttp v1.83 does not expose the cause of ErrBrokenChunk via Unwrap.
	// Distinguish an interrupted read from malformed chunk syntax.
	if chunk, ok := errors.AsType[fasthttp.ErrBrokenChunk](err); ok {
		message := chunk.Error()
		switch {
		case strings.HasSuffix(message, ": "+os.ErrDeadlineExceeded.Error()):
			return fasthttp.ErrTimeout
		case message == io.ErrUnexpectedEOF.Error(), strings.HasSuffix(message, ": "+io.EOF.Error()):
			return io.ErrUnexpectedEOF
		}
	}

	return err
}

func readResponseBody(src *fasthttp.Response, limit int) ([]byte, error) {
	if !src.IsBodyStream() {
		if len(src.Body()) == 0 {
			// Leave any spare capacity in the response pool.
			return []byte{}, nil
		}
		// Transfer ownership before fasthttp returns the response to its pool.
		data := src.SwapBody(nil)
		if limit > 0 && len(data) > limit {
			return nil, fasthttp.ErrBodyTooLarge
		}

		return data, nil
	}

	// Bound eager allocation even if the server advertises a huge length.
	const maxPreallocatedBodySize = 1 << 20
	length := src.Header.ContentLength()
	if limit > 0 && length > limit {
		return nil, fasthttp.ErrBodyTooLarge
	}
	reader := src.BodyStream()
	if length >= 0 && length <= maxPreallocatedBodySize {
		body := make([]byte, length)
		n, err := io.ReadFull(reader, body)

		return body[:n], err
	}

	// Probe one extra byte for bodies of unknown length.
	if limit > 0 && limit < math.MaxInt {
		reader = io.LimitReader(reader, int64(limit)+1)
	}

	body, err := io.ReadAll(reader)
	if len(body) == 0 {
		return []byte{}, err
	}
	if limit > 0 && len(body) > limit {
		return nil, fasthttp.ErrBodyTooLarge
	}

	return body, err
}

func bufferedResponse(src *fasthttp.Response, limit int) (*ResponseImpl, error) {
	body, err := readResponseBody(src, limit)

	// Trailers become available at EOF. The core API exposes them alongside headers.
	headers := responseHeaders(&src.Header)
	appendTrailers(headers, &src.Header)

	return &ResponseImpl{StatusCode: src.StatusCode(), Headers: Headers(headers), Body: body}, err
}

// performRequest uses config timeout as fasthttp client timeout
// ctx is checked after request to respect cancellation and deadlines
func (c *ClientImpl) performRequest(ctx context.Context, method, uri string, cfg *RequestConfig) (Response, error) {
	requestTimeTracker := timetrack.New(ctx)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()

	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	url := c.makeUrl(uri)
	req.SetRequestURI(url)
	req.Header.SetMethod(method)

	if err := c.applyRequestConfig(ctx, req, cfg); err != nil {
		return nil, err
	}

	if timeout := c.config.Timeout(); timeout > 0 {
		req.SetUserValue(nativeDeadlineKey{}, &nativeBudget{timeout: timeout})
		req.SetTimeout(timeout)
	}

	var err error

	if c.config.FollowRedirects() {
		err = c.client.DoRedirects(req, resp, maxRedirectsCount)
	} else {
		err = c.client.Do(req, resp)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// A size error can leave earlier chunks in the fasthttp buffer.
	if errors.Is(err, fasthttp.ErrBodyTooLarge) {
		resp.ResetBody()
	}
	response, readErr := bufferedResponse(resp, c.client.MaxResponseBodySize)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err == nil {
		err = readErr
	}
	err = normalizeReadError(err)

	c.logRequest(ctx, method, url, response, err, requestTimeTracker)

	if err != nil {
		return response, err
	}

	return c.handleStatusCode(response)
}

func (c *ClientImpl) logRequest(
	ctx context.Context,
	method, url string,
	response Response,
	err error,
	tracker *timetrack.TimeTracker,
) {
	tracker.Finish()

	log := c.log.GetLogger(ctx)

	fields := map[string]any{
		"logger":         c.config.Name(),
		"method":         method,
		"url":            url,
		"success":        err == nil && (response == nil || (response.GetStatusCode() >= 200 && response.GetStatusCode() < 300)),
		"execution_time": tracker.Duration().Milliseconds(),
	}

	if response != nil {
		if value, ok := response.GetHeaders()["Content-Type"]; ok {
			fields["content_type"] = strings.Join(value, ",")
		}

		fields["body_bytes"] = len(response.GetBody())
		fields["status_code"] = response.GetStatusCode()
	}

	log = log.WithFields(fields)

	switch {
	case err != nil:
		log.WithError(err).Error(url)
	case response != nil && (response.GetStatusCode() < 200 || response.GetStatusCode() >= 300):
		log.Warn(url)
	default:
		log.Debug(url)
	}
}

func (c *ClientImpl) handleStatusCode(response Response) (Response, error) {
	statusCode := response.GetStatusCode()
	body := response.GetBody()

	switch {
	case statusCode >= 200 && statusCode <= 299:
		return response, nil

	case statusCode == http.StatusNotFound:
		if len(body) > 0 {
			return response, fmt.Errorf("%w: %s", ErrNotFound, body)
		}

		return response, ErrNotFound

	case statusCode == http.StatusBadRequest:
		if len(body) > 0 {
			return response, fmt.Errorf("%w: %s", ErrBadRequest, body)
		}

		return response, ErrBadRequest

	default:
		if len(body) > 0 {
			return response, fmt.Errorf("%w: %d: %s", ErrNon200HttpCode, statusCode, body)
		}

		return response, fmt.Errorf("%w: %d", ErrNon200HttpCode, statusCode)
	}
}
