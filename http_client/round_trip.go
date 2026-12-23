package http_client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpguts"
)

const (
	httpScheme     = "http"
	httpsScheme    = "https"
	acceptEncoding = "Accept-Encoding"
	gzipEncoding   = "gzip"
)

var errInvalidRequest = errors.New("invalid or unsupported HTTP request")

type sdkContextKey struct{}

// per-call state bridges fasthttp's transport signature and http.RoundTripper
type sdkRequest struct {
	ctx           context.Context //nolint:containedctx // scoped to this request and cleared when RoundTrip returns
	tlsState      *tls.ConnectionState
	bodyErr       error
	uploadBody    *requestBody
	omitUserAgent bool
}

type bodyReadError struct{ err error }

func (r bodyReadError) Read([]byte) (int, error) {
	return 0, r.err
}

// fasthttp holds its client map lock during CloseIdleConnections. a blocking
// TLS shutdown must not stall requests to other hosts. weak references let
// fasthttp evict inactive hosts independently of explicit pool cleanup.
type hostRegistry struct {
	hosts sync.Map
}

func (r *hostRegistry) add(host *fasthttp.HostClient) {
	key := weak.Make(host)
	r.hosts.Store(key, struct{}{})
	runtime.AddCleanup(host, func(k weak.Pointer[fasthttp.HostClient]) { r.hosts.Delete(k) }, key)
}

func (r *hostRegistry) closeIdle() {
	r.hosts.Range(func(key, _ any) bool {
		if ref, ok := key.(weak.Pointer[fasthttp.HostClient]); ok {
			if host := ref.Value(); host != nil {
				host.CloseIdleConnections()
			}
		}

		return true
	})
}

// CloseIdleConnections releases idle sockets without interrupting active calls
func (c *ClientImpl) CloseIdleConnections() {
	c.hosts.closeIdle()
	c.streamClient.CloseIdleConnections()
}

// RoundTrip implements http.RoundTripper for buffered SDK calls on the existing pool.
// the SDK owns the target, headers, redirects and status handling
func (c *ClientImpl) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, errInvalidRequest
	}
	src := *req
	var body *requestBody
	if req.Body != nil && req.Body != http.NoBody {
		// the writer, cancellation and reset all share one close
		body = &requestBody{close: sync.OnceValue(req.Body.Close)}
		defer body.Close()
		src.Body = io.NopCloser(req.Body)
		if req.ContentLength > 0 {
			src.Body = io.NopCloser(&countedSource{reader: req.Body, remaining: req.ContentLength, body: body})
		}
	} else if req.ContentLength > 0 {
		return nil, errInvalidRequest
	}
	if req.URL == nil || req.URL.Host == "" || (req.URL.Scheme != httpScheme && req.URL.Scheme != httpsScheme) ||
		req.RequestURI != "" || req.Method == http.MethodConnect || req.Header.Get("Upgrade") != "" {
		return nil, errInvalidRequest
	}
	if !validHeaders(req) {
		return nil, errHeaders
	}
	ctx := req.Context()
	if timeout := c.config.Timeout(); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var request FastHTTPRequest
	ToFastHTTPRequest(&src, &request)
	defer request.Reset()
	if body != nil && request.IsBodyStream() {
		// keep the adapter's length and trailer checks inside the upload gate
		body.Reader = request.BodyStream()
		body.length = request.Header.ContentLength()
		request.SetBodyStream(body, body.length)
	}
	_, explicitAgent := req.Header[fasthttp.HeaderUserAgent]
	call := &sdkRequest{ctx: ctx, uploadBody: body, omitUserAgent: explicitAgent && req.Header.Get(fasthttp.HeaderUserAgent) == ""}
	request.SetUserValue(sdkContextKey{}, call)

	decompress := req.Header.Get(acceptEncoding) == "" && req.Header.Get("Range") == "" && req.Method != http.MethodHead
	if decompress {
		request.Header.Set(acceptEncoding, gzipEncoding)
	}

	response := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(response)
	if err := c.client.Do(&request.Request, response); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	result := call.response(response, req, decompress, c.client.MaxResponseBodySize)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return result, nil
}

func (call *sdkRequest) response(response *fasthttp.Response, req *http.Request, decompress bool, limit int) *http.Response {
	result := ToHTTPResponse(response, req)
	result.TLS = call.tlsState
	if call.bodyErr != nil {
		if length := response.Header.ContentLength(); length >= 0 {
			result.ContentLength = int64(length)
		}
		result.Body = io.NopCloser(io.MultiReader(result.Body, bodyReadError{err: call.bodyErr}))
	}
	if decompress && result.Body != http.NoBody && strings.EqualFold(result.Header.Get("Content-Encoding"), gzipEncoding) {
		decodeGzip(response, result, limit, call.bodyErr)
	}

	return result
}

func decodeGzip(response *fasthttp.Response, result *http.Response, limit int, bodyErr error) {
	var body []byte
	err := bodyErr
	if err == nil {
		body, err = response.BodyGunzipWithLimit(limit)
	}
	if err != nil {
		// a decoding error belongs to the body, the caller still owns the status and headers
		result.Body = io.NopCloser(bodyReadError{err: err})
	} else {
		result.Body = io.NopCloser(bytes.NewReader(body))
	}
	result.Header.Del("Content-Encoding")
	result.Header.Del("Content-Length")
	result.ContentLength = -1
	result.Uncompressed = true
}

var errHeaders = errors.New("invalid request headers")

func validHeaders(req *http.Request) bool {
	if req.Method != "" && !httpguts.ValidHeaderFieldName(req.Method) {
		return false
	}
	if !httpguts.ValidHostHeader(req.Host) || !httpguts.ValidHostHeader(req.URL.Host) {
		return false
	}

	for name, values := range req.Header {
		if !httpguts.ValidHeaderFieldName(name) {
			return false
		}

		for _, value := range values {
			if !httpguts.ValidHeaderFieldValue(value) {
				return false
			}
		}
	}

	return true
}

// the adapter reports a length error without forwarding the excess byte.
// a successful read beyond the limit is still conclusive after cancellation.
type countedSource struct {
	reader    io.Reader
	remaining int64
	body      *requestBody
}

func (s *countedSource) Read(buf []byte) (int, error) {
	n, err := s.reader.Read(buf)
	s.remaining -= int64(n)
	s.body.excess = s.remaining < 0

	return n, err
}

type requestBody struct {
	io.Reader

	close        func() error
	headers      *bufio.Writer
	length       int
	waitContinue func() error
	sent         func() error
	sourceErr    error
	excess       bool
	interrupted  atomic.Bool
}

func (b *requestBody) Close() error {
	return b.close()
}

// the fixed length path can pass a slice of the output buffer to Read.
// headers must be flushed before ReadFrom takes that slice.
func (b *requestBody) WriteTo(dst io.Writer) (int64, error) {
	writer := b.headers
	if err := b.start(); err != nil {
		return 0, err
	}

	// the adapter probes for excess bytes after the declared length. the
	// producer can wait for the server to receive those bytes before EOF.
	if b.length <= 0 || writer == nil {
		return io.Copy(dst, b.Reader)
	}
	const maxCopyBuffer = 32 << 10
	out := &fixedUploadWriter{dst: dst, writer: writer, remaining: b.length, sent: b.sent}

	return io.CopyBuffer(out, struct{ io.Reader }{b}, make([]byte, min(b.length, maxCopyBuffer)))
}

type fixedUploadWriter struct {
	sent      func() error
	dst       io.Writer
	writer    *bufio.Writer
	remaining int
}

func (w *fixedUploadWriter) Write(data []byte) (int, error) {
	written, err := w.dst.Write(data)
	w.remaining -= written
	if err == nil && w.remaining == 0 {
		err = w.writer.Flush()
		if err == nil && w.sent != nil {
			err = w.sent()
		}
	}

	return written, err
}

func (b *requestBody) Read(buf []byte) (int, error) {
	if err := b.start(); err != nil {
		return 0, err
	}

	size, err := b.Reader.Read(buf)
	if b.length > 0 {
		b.length -= size
	}
	if err != nil && (b.excess || !b.interrupted.Load()) {
		switch {
		case !errors.Is(err, io.EOF):
			b.sourceErr = err
		case b.length > 0:
			b.sourceErr = io.ErrUnexpectedEOF
		}
	}

	return size, err
}

func (b *requestBody) start() error {
	if b.headers == nil {
		return nil
	}
	writer := b.headers
	b.headers = nil
	if err := writer.Flush(); err != nil {
		return err
	}
	if b.waitContinue != nil {
		return b.waitContinue()
	}

	return nil
}

func waitForContinue(ctx context.Context, ready <-chan struct{}) error {
	const expectContinueTimeout = time.Second
	timer := time.NewTimer(expectContinueTimeout)
	defer timer.Stop()
	select {
	case <-ready:
	case <-timer.C:
	case <-ctx.Done():
	}

	return ctx.Err()
}
