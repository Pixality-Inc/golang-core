package http_client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/pixality-inc/golang-core/circuit_breaker"
	http2 "github.com/pixality-inc/golang-core/http"
	"github.com/pixality-inc/golang-core/logger"
	"github.com/pixality-inc/golang-core/retry"
)

var errConnRefused = errors.New("dial tcp: connection refused")

func newRetryPolicy(retryNonIdempotent bool) retry.Policy {
	return retry.NewPolicy(
		retry.WithEnabled(true),
		retry.WithMaxAttempts(3),
		retry.WithInitialInterval(10*time.Millisecond),
		retry.WithBackoffCoefficient(2.0),
		retry.WithMaxInterval(100*time.Millisecond),
		retry.WithRetryNonIdempotent(retryNonIdempotent),
	)
}

func newTestClient(t *testing.T, config Config) *ClientImpl {
	t.Helper()

	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), config)
	require.NoError(t, err)

	return client
}

func TestClientImpl_NoRetryNonIdempotentByDefault(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.RetryPolicyValue = newRetryPolicy(false)

	client := newTestClient(t, config)

	_, err := client.Post(context.Background(), "/test", WithBody([]byte(`{}`)))
	require.ErrorIs(t, err, ErrNon200HttpCode)
	assert.Equal(t, int32(1), attempts.Load())
}

func TestClientImpl_RetryNonIdempotentWhenEnabled(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.RetryPolicyValue = newRetryPolicy(true)

	client := newTestClient(t, config)

	resp, err := client.Post(context.Background(), "/test", WithBody([]byte(`{}`)))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.GetStatusCode())
	assert.Equal(t, int32(3), attempts.Load())
}

func TestClientImpl_RetryIdempotentDeleteByDefault(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 2 {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.RetryPolicyValue = newRetryPolicy(false)

	client := newTestClient(t, config)

	resp, err := client.Delete(context.Background(), "/test")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.GetStatusCode())
	assert.Equal(t, int32(2), attempts.Load())
}

func TestClientImpl_Timeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.timeout = 50 * time.Millisecond

	client := newTestClient(t, config)

	_, err := client.Get(context.Background(), "/test")
	require.ErrorIs(t, err, fasthttp.ErrTimeout)
}

func TestClientImpl_ContextCancellation(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t, newTestConfig(server.URL))

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	_, err := client.Get(ctx, "/test")
	require.ErrorIs(t, err, context.Canceled)
}

// Cancel only when the client starts reading the body, after it has received the headers.
type cancelOnReadTransport struct {
	cancel context.CancelFunc
	status int
}

func (tr cancelOnReadTransport) RoundTrip(_ *fasthttp.HostClient, _ *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	resp.SetStatusCode(tr.status)
	resp.SetBodyStream(tr, -1)

	return false, nil
}

func (tr cancelOnReadTransport) Read([]byte) (int, error) {
	tr.cancel()

	return 0, io.EOF
}

func TestClientImpl_CancelWhileBufferingResponse(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newTestClient(t, newTestConfig("http://example.test"))
	client.client.Transport = cancelOnReadTransport{cancel: cancel, status: http.StatusOK}

	response, err := client.Get(ctx, "/")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, response)
}

func TestClientImpl_GetStreamCancelWhileBufferingError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newTestClient(t, newTestConfig("http://example.test"))
	client.client.Transport = cancelOnReadTransport{cancel: cancel, status: http.StatusBadGateway}

	response, err := client.GetStream(ctx, "/")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, response)
}

func TestClientImpl_FollowRedirects(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)

			return
		}

		w.WriteHeader(http.StatusOK)

		_, err := w.Write([]byte("final"))
		assert.NoError(t, err)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.followRedirects = true

	client := newTestClient(t, config)

	resp, err := client.Get(context.Background(), "/start")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.GetStatusCode())
	assert.Equal(t, "final", string(resp.GetBody()))
}

func TestClientImpl_RetryTruncatedRedirect(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			writeTestString(t, w, "final")

			return
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Location", "/final")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusFound)
			writeTestString(t, w, "abc")

			return
		}
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	defer server.Close()

	for _, stream := range []bool{false, true} {
		for _, testCase := range []struct {
			follow      bool
			maxAttempts int
			wantCalls   int32
		}{
			{true, 2, 2},
			{true, 1, 1},
			{false, 2, 1},
		} {
			client := newTestClient(t, &ConfigYaml{
				BaseUrlValue:            server.URL,
				StreamResponseBodyValue: stream,
				FollowRedirectsValue:    testCase.follow,
				RetryPolicyValue:        &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: testCase.maxAttempts},
			})
			attempts.Store(0)
			resp, err := client.Get(t.Context(), "/start")
			assert.Equal(t, testCase.wantCalls, attempts.Load(), "stream=%v case=%+v", stream, testCase)
			if testCase.wantCalls == 1 {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)

				continue
			}
			require.NoError(t, err)
			assert.Equal(t, "final", string(resp.GetBody()))
		}
	}
}

func TestClientImpl_TruncatedChunkedRedirect(t *testing.T) {
	t.Parallel()

	var starts, finals atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			finals.Add(1)
			w.WriteHeader(http.StatusNoContent)

			return
		}
		starts.Add(1)
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTestString(t, conn, "HTTP/1.1 302 Found\r\nLocation: /final\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r")
	}))
	defer server.Close()

	for _, testCase := range []struct {
		stream bool
		policy *retry.ConfigYaml
		want   int
	}{
		{false, nil, fasthttp.DefaultMaxIdemponentCallAttempts},
		{false, &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2}, 2},
		{true, nil, 1},
	} {
		starts.Store(0)
		finals.Store(0)
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			FollowRedirectsValue:    true,
			StreamResponseBodyValue: testCase.stream,
			RetryPolicyValue:        testCase.policy,
		})
		resp, err := client.Get(t.Context(), "/start")
		assert.EqualValues(t, testCase.want, starts.Load())
		if testCase.stream {
			require.NoError(t, err)
			assert.EqualValues(t, 1, finals.Load())
			assert.Equal(t, http.StatusNoContent, resp.GetStatusCode())

			continue
		}
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.Zero(t, finals.Load())
		assert.Equal(t, "abc", string(resp.GetBody()))
	}
}

func TestReadResponseBody_EmptyDoesNotRetainBuffer(t *testing.T) {
	t.Parallel()

	var resp fasthttp.Response
	resp.SetStatusCode(http.StatusNoContent)
	// A reused response can have a large buffer even when it contains no data.
	resp.SwapBody(make([]byte, 0, 1<<20))
	defer resp.Reset()

	body, err := readResponseBody(&resp, 0)
	require.NoError(t, err)
	assert.Empty(t, body)
	assert.Zero(t, cap(body))
}

func TestClientImpl_EmptyStreamedBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/close" {
			w.Header().Set("Connection", "close")
			w.Header().Set("Transfer-Encoding", "identity")
		}
		assert.NoError(t, http.NewResponseController(w).Flush())
	}))
	defer server.Close()

	client := newTestClient(t, &ConfigYaml{BaseUrlValue: server.URL, StreamResponseBodyValue: true})
	for _, path := range []string{"/chunked", "/close"} {
		resp, err := client.Get(t.Context(), path)
		require.NoError(t, err)
		assert.Empty(t, resp.GetBody())
		assert.Zero(t, cap(resp.GetBody()), "path=%s", path)
	}
}

func TestClientImpl_RedirectBodyLimit(t *testing.T) {
	t.Parallel()

	var truncatedAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			writeTestString(t, w, "ok")
		case "/large":
			writeTestString(t, w, "abcdef")
		case "/truncated":
			truncatedAttempts.Add(1)
			w.Header().Set("Location", "/ok")
			w.Header().Set("Content-Length", r.URL.Query().Get("length"))
			w.WriteHeader(http.StatusFound)
			writeTestString(t, w, "abcd")
		default:
			w.Header().Set("Location", r.URL.Query().Get("to"))
			if r.URL.Path == "/chunked" {
				w.WriteHeader(http.StatusFound)
				assert.NoError(t, http.NewResponseController(w).Flush())
			} else {
				w.Header().Set("Content-Length", "6")
				w.WriteHeader(http.StatusFound)
			}
			writeTestString(t, w, "abcdef")
		}
	}))
	defer server.Close()

	for _, stream := range []bool{false, true} {
		for _, policy := range []*retry.ConfigYaml{nil, {EnabledValue: true, MaxAttemptsValue: 2}} {
			client := newTestClient(t, &ConfigYaml{
				BaseUrlValue:             server.URL,
				StreamResponseBodyValue:  stream,
				FollowRedirectsValue:     true,
				MaxResponseBodySizeValue: 3,
				MaxConnsPerHostValue:     1,
				RetryPolicyValue:         policy,
			})
			resp, err := client.Get(t.Context(), "/start?to=/ok")
			require.NoError(t, err, "stream=%v policy=%+v", stream, policy)
			assert.Equal(t, "ok", string(resp.GetBody()))

			chunked, err := client.Get(t.Context(), "/chunked?to=/ok")
			require.NoError(t, err)
			assert.Equal(t, "ok", string(chunked.GetBody()))

			// fasthttp normally drains redirect bodies up to 8 KiB.
			for _, length := range []string{"6", "8192", "8193"} {
				truncatedAttempts.Store(0)
				final, err := client.Get(t.Context(), "/truncated?length="+length)
				require.NoError(t, err, "length=%s stream=%v policy=%+v", length, stream, policy)
				assert.Equal(t, "ok", string(final.GetBody()))
				assert.EqualValues(t, 1, truncatedAttempts.Load())
			}

			large, err := client.Get(t.Context(), "/start?to=/large")
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
			assert.Equal(t, http.StatusOK, large.GetStatusCode())
			assert.Empty(t, large.GetBody())
			assert.Equal(t, "ok", string(resp.GetBody()))
		}
	}
}

func TestClientImpl_MissingLocationOverLimit(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusFound)
		if r.URL.Path == "/chunked" {
			assert.NoError(t, http.NewResponseController(w).Flush())
		}
		writeTestString(t, w, "abcdef")
	}))
	defer server.Close()

	for _, stream := range []bool{false, true} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:             server.URL,
			FollowRedirectsValue:     true,
			StreamResponseBodyValue:  stream,
			MaxResponseBodySizeValue: 3,
		})
		for _, path := range []string{"/fixed", "/chunked"} {
			resp, err := client.Get(t.Context(), path)
			require.ErrorIs(t, err, fasthttp.ErrMissingLocation, "stream=%v path=%s", stream, path)
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge, "stream=%v path=%s", stream, path)
			assert.Empty(t, resp.GetBody())
		}
	}
}

func TestClientImpl_MissingLocationKeepsBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusFound)
		assert.NoError(t, http.NewResponseController(w).Flush())
		writeTestString(t, w, "abc")
	}))
	defer server.Close()

	for _, policy := range []*retry.ConfigYaml{nil, {EnabledValue: true, MaxAttemptsValue: 2}} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			FollowRedirectsValue:    true,
			StreamResponseBodyValue: true,
			RetryPolicyValue:        policy,
		})
		resp, err := client.Get(t.Context(), "/")
		require.ErrorIs(t, err, fasthttp.ErrMissingLocation)
		assert.Equal(t, http.StatusFound, resp.GetStatusCode())
		assert.Equal(t, "abc", string(resp.GetBody()))
	}
}

func TestClientImpl_NoFollowRedirects(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	defer server.Close()

	client := newTestClient(t, newTestConfig(server.URL))

	resp, err := client.Get(context.Background(), "/start")
	require.ErrorIs(t, err, ErrNon200HttpCode)
	assert.Equal(t, http.StatusFound, resp.GetStatusCode())
}

func TestClientImpl_RequestIdPropagation(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-request-id", r.Header.Get("X-Request-ID"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.useRequestId = true

	client := newTestClient(t, config)

	ctx := context.WithValue(context.Background(), http2.RequestIdValueKey, "test-request-id") //nolint:staticcheck

	_, err := client.Get(ctx, "/test")
	require.NoError(t, err)
}

func TestClientImpl_NoRequestIdWithoutContextValue(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("X-Request-ID"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.useRequestId = true

	client := newTestClient(t, config)

	_, err := client.Get(context.Background(), "/test")
	require.NoError(t, err)
}

func TestClientImpl_BothFormDataAndBody(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, newTestConfig("http://localhost"))

	formData := NewFormDataImpl()
	require.NoError(t, formData.AddField("field", "value"))

	_, err := client.Post(context.Background(), "/test",
		WithFormData(formData),
		WithBody([]byte(`{}`)))
	require.ErrorIs(t, err, ErrBothFormDataAndBody)
}

func TestClientImpl_EmptyBaseUrl(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/absolute", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t, newTestConfig(""))

	resp, err := client.Get(context.Background(), server.URL+"/absolute")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.GetStatusCode())
}

func TestClientImpl_CircuitBreakerOpensAfterFailures(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	config := &testConfigWithCB{
		testConfig: newTestConfig(server.URL),
		cbConfig: &circuit_breaker.ConfigYaml{
			EnabledValue:             true,
			NameValue:                "test_cb",
			ConsecutiveFailuresValue: 3,
		},
	}

	client := newTestClient(t, config)

	for range 5 {
		_, err := client.Get(context.Background(), "/test")
		require.Error(t, err)
	}

	assert.Equal(t, int32(3), attempts.Load())
}

func TestClientImpl_CircuitBreakerIgnores4xx(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	config := &testConfigWithCB{
		testConfig: newTestConfig(server.URL),
		cbConfig: &circuit_breaker.ConfigYaml{
			EnabledValue:             true,
			NameValue:                "test_cb_4xx",
			ConsecutiveFailuresValue: 3,
		},
	}

	client := newTestClient(t, config)

	for range 5 {
		_, err := client.Get(context.Background(), "/test")
		require.ErrorIs(t, err, ErrNotFound)
	}

	assert.Equal(t, int32(5), attempts.Load())
}

func TestShouldIgnoreErrorForCircuitBreaker(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{"nil", nil, false},
		{"context canceled", context.Canceled, true},
		{"not found", ErrNotFound, true},
		{"bad request", ErrBadRequest, true},
		{"forbidden 403", fmt.Errorf("%w: %d", ErrNon200HttpCode, http.StatusForbidden), true},
		{"unauthorized 401", fmt.Errorf("%w: %d", ErrNon200HttpCode, http.StatusUnauthorized), true},
		{"server error 500", fmt.Errorf("%w: %d", ErrNon200HttpCode, http.StatusInternalServerError), false},
		{"bad gateway 502", fmt.Errorf("%w: %d", ErrNon200HttpCode, http.StatusBadGateway), false},
		{"net timeout", &net.DNSError{Err: "timeout", IsTimeout: true}, false},
		{"connection refused", errConnRefused, false},
		{"unknown error", errors.ErrUnsupported, false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, testCase.expected, ShouldIgnoreErrorForCircuitBreaker(testCase.err))
		})
	}
}

func TestClientImpl_WithHeadersAndQueryParams(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "value-1", r.Header.Get("X-First"))
		assert.Equal(t, "value-2", r.Header.Get("X-Second"))
		assert.Equal(t, "bar", r.URL.Query().Get("foo"))
		assert.Equal(t, "qux", r.URL.Query().Get("baz"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t, newTestConfig(server.URL))

	_, err := client.Get(context.Background(), "/test",
		WithHeaders(Headers{
			"X-First":  []string{"value-1"},
			"X-Second": []string{"value-2"},
		}),
		WithQueryParams(QueryParams{
			"foo": "bar",
			"baz": "qux",
		}))
	require.NoError(t, err)
}

func TestFormData_BuildCaching(t *testing.T) {
	t.Parallel()

	formData := NewFormDataImpl()
	require.NoError(t, formData.AddField("field", "value"))

	firstBody, firstContentType, err := formData.Build()
	require.NoError(t, err)
	require.NotNil(t, firstBody)
	assert.Contains(t, firstContentType, "multipart/form-data")
	assert.Contains(t, firstBody.String(), "value")

	secondBody, secondContentType, err := formData.Build()
	require.NoError(t, err)
	assert.Same(t, firstBody, secondBody)
	assert.Equal(t, firstContentType, secondContentType)
}

func TestResponseImpl_DecodeJSON(t *testing.T) {
	t.Parallel()

	response := &ResponseImpl{
		StatusCode: http.StatusOK,
		Body:       []byte(`{"name":"John"}`),
	}

	var decoded struct {
		Name string `json:"name"`
	}

	require.NoError(t, response.DecodeJSON(&decoded))
	assert.Equal(t, "John", decoded.Name)

	response.Body = []byte("not json")
	require.Error(t, response.DecodeJSON(&decoded))
}

func TestResponseImpl_String(t *testing.T) {
	t.Parallel()

	response := &ResponseImpl{
		StatusCode: http.StatusTeapot,
		Body:       []byte("hello"),
	}

	assert.Equal(t, "StatusCode: 418, Body: hello", response.String())
}

func generateTestCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	return certPEM, keyPEM
}

func writeTempFile(t *testing.T, name string, content []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, content, 0o600))

	return path
}

func TestNewClientImpl_TLSRootCA(t *testing.T) {
	t.Parallel()

	certPEM, _ := generateTestCert(t)

	config := newTestConfig("")
	config.tlsRootCAFile = writeTempFile(t, "ca.pem", certPEM)

	client := newTestClient(t, config)
	require.NotNil(t, client.client.TLSConfig)
	assert.NotNil(t, client.client.TLSConfig.RootCAs)
}

func TestNewClientImpl_TLSRootCAFileNotFound(t *testing.T) {
	t.Parallel()

	config := newTestConfig("")
	config.tlsRootCAFile = "/nonexistent/ca.pem"

	_, err := NewClientImpl(logger.NewLoggableImplWithService("test"), config)
	require.ErrorIs(t, err, ErrTLSConfig)
}

func TestNewClientImpl_TLSRootCAInvalidPEM(t *testing.T) {
	t.Parallel()

	config := newTestConfig("")
	config.tlsRootCAFile = writeTempFile(t, "ca.pem", []byte("not a pem"))

	_, err := NewClientImpl(logger.NewLoggableImplWithService("test"), config)
	require.ErrorIs(t, err, ErrTLSConfig)
}

func TestNewClientImpl_TLSClientCertificate(t *testing.T) {
	t.Parallel()

	certPEM, keyPEM := generateTestCert(t)

	config := newTestConfig("")
	config.tlsClientCertFile = writeTempFile(t, "cert.pem", certPEM)
	config.tlsClientKeyFile = writeTempFile(t, "key.pem", keyPEM)

	client := newTestClient(t, config)
	require.NotNil(t, client.client.TLSConfig)
	assert.Len(t, client.client.TLSConfig.Certificates, 1)
}

func TestNewClientImpl_TLSClientCertificateInvalid(t *testing.T) {
	t.Parallel()

	config := newTestConfig("")
	config.tlsClientCertFile = writeTempFile(t, "cert.pem", []byte("bad cert"))
	config.tlsClientKeyFile = writeTempFile(t, "key.pem", []byte("bad key"))

	_, err := NewClientImpl(logger.NewLoggableImplWithService("test"), config)
	require.ErrorIs(t, err, ErrTLSConfig)
}

type invalidURLConfig struct {
	*ConfigYaml

	attempts int
}

func (c *invalidURLConfig) BaseUrl() string {
	c.attempts++

	return "ftp://example.test"
}

func TestClientImpl_NoRetryOnUnsupportedScheme(t *testing.T) {
	t.Parallel()

	cfg := &invalidURLConfig{ConfigYaml: &ConfigYaml{
		RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 3},
	}}
	client := newTestClient(t, cfg)
	_, err := client.Get(t.Context(), "/")
	require.ErrorContains(t, err, "unsupported protocol")
	assert.Equal(t, 1, cfg.attempts)
}

func TestClientImpl_RecoversFromClosedKeepAlive(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		policy *retry.ConfigYaml
	}{
		{"no_policy", nil},
		{"disabled", &retry.ConfigYaml{EnabledValue: false, MaxAttemptsValue: 1}},
		{"enabled", &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeTestString(t, w, "ok")
			}))
			defer server.Close()

			client := newTestClient(t, &ConfigYaml{
				BaseUrlValue:         server.URL,
				MaxConnsPerHostValue: 1,
				RetryPolicyValue:     testCase.policy,
			})
			defer client.client.CloseIdleConnections()

			// Leave an idle connection in the client pool, then close it from the server.
			_, err := client.Get(t.Context(), "/")
			require.NoError(t, err)
			server.CloseClientConnections()

			resp, err := client.Get(t.Context(), "/")
			require.NoError(t, err)
			require.Equal(t, "ok", string(resp.GetBody()))
			server.CloseClientConnections()

			stream, err := client.GetStream(t.Context(), "/")
			require.NoError(t, err)
			defer stream.GetBody().Close()
			body, err := io.ReadAll(stream.GetBody())
			require.NoError(t, err)
			assert.Equal(t, "ok", string(body))
			assert.EqualValues(t, 3, calls.Load())
		})
	}
}

func TestClientImpl_RetryConnectionErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestString(t, w, "ok")
	}))
	t.Cleanup(server.Close)

	for _, testCase := range []struct {
		name string
		err  error
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{"dial_timeout", fmt.Errorf("dial: %w", fasthttp.ErrDialTimeout)},
		{"tls_handshake_timeout", fasthttp.ErrTLSHandshakeTimeout},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, &ConfigYaml{
				BaseUrlValue:     server.URL,
				RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2},
			})
			var attempts atomic.Int32
			client.client.Dial = func(addr string) (net.Conn, error) {
				if attempts.Add(1) == 1 {
					return nil, testCase.err
				}

				return (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
			}

			resp, err := client.Get(t.Context(), "/")
			require.NoError(t, err)
			assert.Equal(t, "ok", string(resp.GetBody()))
			assert.EqualValues(t, 2, attempts.Load())
		})
	}
}

type failingWriteConn struct {
	net.Conn

	err error
}

func (c failingWriteConn) Write([]byte) (int, error) {
	return 0, &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", c.err)}
}

func TestClientImpl_RetryWriteErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestString(t, w, "ok")
	}))
	t.Cleanup(server.Close)

	twoAttempts := &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2}
	oneAttempt := &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 1}
	for _, testCase := range []struct {
		name      string
		method    string
		err       error
		policy    *retry.ConfigYaml
		wantRetry bool
	}{
		{"broken_pipe", http.MethodGet, syscall.EPIPE, twoAttempts, true},
		{"reset", http.MethodGet, syscall.ECONNRESET, twoAttempts, true},
		{"single_attempt", http.MethodGet, syscall.EPIPE, oneAttempt, false},
		{"post", http.MethodPost, syscall.ECONNRESET, twoAttempts, false},
		{"default_put", http.MethodPut, syscall.EPIPE, nil, true},
		{"default_post", http.MethodPost, syscall.EPIPE, nil, false},
		{"default_query", "QUERY", syscall.EPIPE, nil, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, &ConfigYaml{
				BaseUrlValue:     server.URL,
				RetryPolicyValue: testCase.policy,
			})
			var attempts atomic.Int32
			client.client.Dial = func(addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
				if err == nil && attempts.Add(1) == 1 {
					return failingWriteConn{Conn: conn, err: testCase.err}, nil
				}

				return conn, err
			}

			resp, err := client.Do(t.Context(), testCase.method, "/")
			if !testCase.wantRetry {
				require.ErrorIs(t, err, testCase.err)
				assert.EqualValues(t, 1, attempts.Load())

				return
			}
			require.NoError(t, err)
			assert.Equal(t, "ok", string(resp.GetBody()))
			assert.EqualValues(t, 2, attempts.Load())
		})
	}
}

func TestClientImpl_RetryTruncatedHeaders(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			defer conn.Close()
			// Close before the empty line terminating the response headers.
			writeTestString(t, conn, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n")

			return
		}
		writeTestString(t, w, "ok")
	}))
	defer server.Close()

	for _, stream := range []bool{false, true} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			StreamResponseBodyValue: stream,
			RetryPolicyValue:        &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2},
		})
		attempts.Store(0)
		resp, err := client.Get(t.Context(), "/")
		require.NoError(t, err, "stream=%v", stream)
		assert.Equal(t, "ok", string(resp.GetBody()))
		assert.EqualValues(t, 2, attempts.Load())
	}
}

func TestClientImpl_ResponseBodyTimeout(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", "6")
		writeTestString(t, w, "abc")
		assert.NoError(t, http.NewResponseController(w).Flush())
		<-r.Context().Done()
	}))
	defer server.Close()

	timeout := 250 * time.Millisecond
	for _, stream := range []bool{false, true} {
		for _, cfg := range []*ConfigYaml{
			{TimeoutValue: timeout},
			{ReadTimeoutValue: &timeout},
			{ReadTimeoutValue: &timeout, RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 1}},
		} {
			cfg.BaseUrlValue = server.URL
			cfg.StreamResponseBodyValue = stream
			client := newTestClient(t, cfg)
			attempts.Store(0)
			response, err := client.Get(t.Context(), "/")
			require.ErrorIs(t, err, fasthttp.ErrTimeout, "stream=%v", stream)
			require.NotNil(t, response)
			assert.Equal(t, "abc", string(response.GetBody()))

			// A read timeout applies per attempt. A request timeout spans all attempts.
			wantAttempts := 1
			if cfg.ReadTimeout() > 0 && cfg.RetryPolicyValue == nil {
				wantAttempts = fasthttp.DefaultMaxIdemponentCallAttempts
			}
			assert.EqualValues(t, wantAttempts, attempts.Load())
		}
	}
}

type switchingRetryConfig struct {
	*ConfigYaml

	enabled atomic.Bool
}

func (c *switchingRetryConfig) RetryPolicy() retry.Policy {
	return &retry.ConfigYaml{EnabledValue: c.enabled.Load(), MaxAttemptsValue: 2}
}

func TestClientImpl_RetryPolicyChangeDuringRequest(t *testing.T) {
	t.Parallel()

	cfg := &switchingRetryConfig{ConfigYaml: &ConfigYaml{}}
	cfg.enabled.Store(true)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cfg.enabled.Store(false)
		attempts.Add(1)
		w.Header().Set("Content-Length", "10")
		writeTestString(t, w, "abc")
	}))
	defer server.Close()

	cfg.BaseUrlValue = server.URL
	client := newTestClient(t, cfg)
	for range 2 {
		attempts.Store(0)
		_, err := client.Get(t.Context(), "/")
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.EqualValues(t, 2, attempts.Load())
	}
}

func TestClientImpl_RetryBudgetOnTruncatedResponse(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", "10")
		writeTestString(t, w, "abc")
	}))
	defer server.Close()

	for _, stream := range []bool{false, true} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			StreamResponseBodyValue: stream,
			RetryPolicyValue:        &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2},
		})
		attempts.Store(0)
		_, err := client.Get(t.Context(), "/")
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.EqualValues(t, 2, attempts.Load(), "stream=%v", stream)
	}
}

func TestClientImpl_NoReplayOnCloseDelimitedTimeout(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) > 1 {
			writeTestString(t, w, "unexpected replay")

			return
		}
		// Flush a partial response whose end is signaled only by closing the connection.
		w.Header().Set("Connection", "close")
		w.Header().Set("Transfer-Encoding", "identity")
		w.WriteHeader(http.StatusBadRequest)
		writeTestString(t, w, "abc")
		assert.NoError(t, http.NewResponseController(w).Flush())
		<-done
	}))
	defer server.Close()
	defer close(done)

	timeout := 250 * time.Millisecond
	for _, policy := range []*retry.ConfigYaml{nil, {EnabledValue: false}} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			StreamResponseBodyValue: true,
			ReadTimeoutValue:        &timeout,
			RetryPolicyValue:        policy,
		})
		attempts.Store(0)
		resp, err := client.Put(t.Context(), "/", WithBody([]byte("payload")))
		assert.EqualValues(t, 1, attempts.Load())
		require.ErrorIs(t, err, fasthttp.ErrTimeout)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusBadRequest, resp.GetStatusCode())
		assert.Equal(t, "abc", string(resp.GetBody()))
	}
}

func TestClientImpl_NoReplayOnStreamedChunkError(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) > 1 {
			writeTestString(t, w, "unexpected replay")

			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		if r.URL.Path == "/invalid" {
			writeTestString(t, conn, "HTTP/1.1 400 Bad Request\r\nTransfer-Encoding: chunked\r\n\r\n1x\r\na\r\n0\r\n\r\n")

			return
		}
		// Close between the CR and LF terminating the chunk. Neither byte is payload.
		writeTestString(t, conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r")
	}))
	defer server.Close()

	for _, cfg := range []*ConfigYaml{
		{StreamResponseBodyValue: true},
		{StreamResponseBodyValue: true, MaxResponseBodySizeValue: 3},
		{StreamResponseBodyValue: true, RetryPolicyValue: &retry.ConfigYaml{EnabledValue: false}},
		{MaxResponseBodySizeValue: 3, RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 1}},
	} {
		cfg.BaseUrlValue = server.URL
		client := newTestClient(t, cfg)
		attempts.Store(0)
		resp, err := client.Put(t.Context(), "/invalid", WithBody([]byte("payload")))
		assert.EqualValues(t, 1, attempts.Load())
		var broken fasthttp.ErrBrokenChunk
		require.ErrorAs(t, err, &broken)
		assert.Equal(t, http.StatusBadRequest, resp.GetStatusCode())

		attempts.Store(0)
		resp, err = client.Put(t.Context(), "/truncated")
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.Equal(t, "abc", string(resp.GetBody()), "limit=%d", cfg.MaxResponseBodySize())
		assert.EqualValues(t, 1, attempts.Load())
	}
}

func TestClientImpl_ChunkFramingErrors(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		const headers = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
		switch r.URL.Path {
		case "/invalid":
			writeTestString(t, conn, headers+"1x\r\na\r\n0\r\n\r\n")

			return
		case "/truncated":
			writeTestString(t, conn, headers+"3\r\nabc")

			return
		case "/partial-crlf":
			writeTestString(t, conn, headers+"3\r\nabc\r")

			return
		case "/trailers":
			writeTestString(t, conn, headers+"3\r\nabc\r\n0\r\n")

			return
		}

		// Delay the CRLF after a complete chunk, inside fasthttp's chunk parser.
		writeTestString(t, conn, headers+"1\r\na")
		<-done
	}))
	defer server.Close()
	defer close(done)

	timeout := 250 * time.Millisecond
	for _, stream := range []bool{false, true} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			StreamResponseBodyValue: stream,
			ReadTimeoutValue:        &timeout,
			RetryPolicyValue:        &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2},
		})
		attempts.Store(0)
		_, err := client.Get(t.Context(), "/invalid")
		var broken fasthttp.ErrBrokenChunk
		require.ErrorAs(t, err, &broken)
		assert.EqualValues(t, 1, attempts.Load())

		for _, path := range []string{"/truncated", "/partial-crlf", "/trailers"} {
			attempts.Store(0)
			resp, err := client.Get(t.Context(), path)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF, "stream=%v path=%s", stream, path)
			require.NotNil(t, resp)
			assert.Equal(t, "abc", string(resp.GetBody()))
			assert.EqualValues(t, 2, attempts.Load())
		}

		attempts.Store(0)
		_, err = client.Get(t.Context(), "/slow")
		require.ErrorIs(t, err, fasthttp.ErrTimeout, "stream=%v", stream)
		assert.EqualValues(t, 2, attempts.Load())
	}
}

func TestClientImpl_NoRetryOnResponseTooLarge(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		switch r.URL.Path {
		case "/close":
			w.Header().Set("Connection", "close")
			w.Header().Set("Transfer-Encoding", "identity")
			assert.NoError(t, http.NewResponseController(w).Flush())
		case "/chunked":
			assert.NoError(t, http.NewResponseController(w).Flush())
		case "/multiple":
			writeTestString(t, w, "abc")
			assert.NoError(t, http.NewResponseController(w).Flush())
			writeTestString(t, w, "def")

			return
		}
		writeTestString(t, w, "0123456789")
	}))
	defer server.Close()

	policy := &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 3}
	for _, cfg := range []*ConfigYaml{
		{RetryPolicyValue: policy},
		{StreamResponseBodyValue: true, RetryPolicyValue: policy},
		{StreamResponseBodyValue: true},
	} {
		cfg.BaseUrlValue = server.URL
		cfg.MaxResponseBodySizeValue = 5
		client := newTestClient(t, cfg)
		for _, path := range []string{"/fixed", "/chunked", "/multiple", "/close"} {
			attempts.Store(0)
			response, err := client.Get(t.Context(), path)
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge, "stream=%v path=%s", cfg.StreamResponseBody(), path)
			require.NotNil(t, response)
			assert.Empty(t, response.GetBody(), "stream=%v path=%s", cfg.StreamResponseBody(), path)
			assert.EqualValues(t, 1, attempts.Load())
		}
	}
}

func TestClientImpl_ResponseBodyAtLimit(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, http.NewResponseController(w).Flush())
		writeTestString(t, w, "12345")
	}))
	defer server.Close()

	for _, policy := range []*retry.ConfigYaml{nil, {EnabledValue: true, MaxAttemptsValue: 1}} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:             server.URL,
			MaxResponseBodySizeValue: 5,
			StreamResponseBodyValue:  true,
			RetryPolicyValue:         policy,
		})
		response, err := client.Get(t.Context(), "/")
		require.NoError(t, err)
		assert.Equal(t, "12345", string(response.GetBody()))
	}
}

func TestClientImpl_RetryTruncatedResponse(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Length", "10")
			writeTestString(t, w, "abc")

			return
		}

		writeTestString(t, w, "complete")
	}))
	defer server.Close()

	for _, policy := range []*retry.ConfigYaml{
		nil,
		{EnabledValue: false},
		{EnabledValue: true, MaxAttemptsValue: 2},
	} {
		client := newTestClient(t, &ConfigYaml{
			BaseUrlValue:            server.URL,
			StreamResponseBodyValue: true,
			RetryPolicyValue:        policy,
		})
		attempts.Store(0)
		response, err := client.Get(t.Context(), "/")
		require.NoError(t, err, "policy=%+v", policy)
		assert.Equal(t, "complete", string(response.GetBody()))
		assert.EqualValues(t, 2, attempts.Load())
	}
}
