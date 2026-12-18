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
	streamClient   *http.Client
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
		Name:                      config.Name(),
		MaxIdemponentCallAttempts: 1, // The core retry policy owns the attempt budget.
		MaxConnsPerHost:           config.MaxConnsPerHost(),
		MaxIdleConnDuration:       config.MaxIdleConnDuration(),
		MaxConnWaitTimeout:        config.MaxConnWaitTimeout(),
		MaxConnDuration:           config.MaxConnDuration(),
		ReadBufferSize:            config.ReadBufferSize(),
		WriteBufferSize:           config.WriteBufferSize(),
		MaxResponseBodySize:       config.MaxResponseBodySize(),
		NoDefaultUserAgentHeader:  false,
		DisablePathNormalizing:    false,
		StreamResponseBody:        config.StreamResponseBody(),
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
		streamClient:   newStreamClient(config, tlsConfig, streamConnectTimeout(config.Timeout())),
		circuitBreaker: circuitBreaker,
	}, nil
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

func shouldRetryResponse(response Response, err error) bool {
	if errors.Is(err, fasthttp.ErrBodyTooLarge) {
		return false
	}

	if response == nil {
		return retry.ShouldRetry(0, err)
	}

	status := response.GetStatusCode()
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

func (c *ClientImpl) Do(ctx context.Context, method, uri string, opts ...RequestOption) (Response, error) {
	cfg := applyOptions(opts...)

	executeRequest := func() (Response, error) {
		policy := c.config.RetryPolicy()
		if policy != nil && retry.ShouldRetryMethod(method, policy) {
			return retry.DoWithCondition(
				ctx,
				policy,
				c.log,
				func() (Response, error) {
					return c.performRequest(ctx, method, uri, cfg)
				},
				shouldRetryResponse,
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
	body, err := retry.DoWithCondition(ctx, c.config.RetryPolicy(), c.log,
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
		data := src.Body()
		if limit > 0 && len(data) > limit {
			return nil, fasthttp.ErrBodyTooLarge
		}
		body := make([]byte, len(data))
		copy(body, data)

		return body, nil
	}

	// fasthttp ignores MaxResponseBodySize for streams. Probe one extra byte
	// for chunked and close-delimited responses whose length is unknown.
	reader := src.BodyStream()
	if limit > 0 && limit < math.MaxInt {
		if src.Header.ContentLength() > limit {
			return nil, fasthttp.ErrBodyTooLarge
		}
		reader = io.LimitReader(reader, int64(limit)+1)
	}

	body, err := io.ReadAll(reader)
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

	req.SetTimeout(c.config.Timeout())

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
