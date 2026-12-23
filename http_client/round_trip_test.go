package http_client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/pixality-inc/golang-core/logger"
	"github.com/pixality-inc/golang-core/retry"
)

func TestRoundTripSharedPool(t *testing.T) {
	t.Parallel()
	const target = "/path//item%2Fname?x=a%2Bb&x=c"
	peers := make(chan string, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		if r.URL.Path == "/native" {
			w.WriteHeader(http.StatusNoContent)

			return
		}
		assert.Equal(t, target, r.RequestURI)
		assert.Empty(t, r.Header.Get("X-Native"))
		assert.Equal(t, "special.test", r.Host)
		w.Header().Set("Location", "/native")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	cfg := &ConfigYaml{BaseUrlValue: server.URL, InsecureSkipVerifyValue: true, MaxConnsPerHostValue: 1, FollowRedirectsValue: true, BaseHeadersValue: Headers{"X-Native": {"yes"}}}
	client := newTestClient(t, cfg)
	defer client.CloseIdleConnections()
	_, err := client.Get(t.Context(), "/native")
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+target, nil)
	require.NoError(t, err)
	req.Host = "special.test"
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Same(t, req, resp.Request)
	require.NotNil(t, resp.TLS)
	require.True(t, resp.TLS.HandshakeComplete)
	require.NotEmpty(t, resp.TLS.PeerCertificates)
	_, err = client.Get(t.Context(), "/native")
	require.NoError(t, err)
	require.Len(t, peers, 3)
	first := <-peers
	require.Equal(t, first, <-peers)
	require.Equal(t, first, <-peers)
}

func TestRoundTripSDK(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "checkout", string(data))
		assert.Equal(t, "gzip", r.Header.Get("Accept-Encoding"))
		w.Header().Add("X-Item", "one")
		w.Header().Add("X-Item", "two")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, err = w.Write(fasthttp.AppendGzipBytes(nil, []byte("busy")))
		assert.NoError(t, err)
	}))
	defer server.Close()
	cfg := &ConfigYaml{RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 3, RetryNonIdempotentValue: true}, StreamResponseBodyValue: true}
	client := &http.Client{Transport: newTestClient(t, cfg)}
	defer client.CloseIdleConnections()
	body := &sdkBody{Reader: strings.NewReader("checkout")}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, body)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.True(t, resp.Uncompressed)
	require.Equal(t, []string{"one", "two"}, resp.Header.Values("X-Item"))
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "busy", string(data))
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 1, body.closes.Load())
}

type sdkBody struct {
	io.Reader

	closes atomic.Int32
}

func (body *sdkBody) Close() error {
	body.closes.Add(1)

	return nil
}

func TestRoundTripBounds(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			_, err := w.Write(fasthttp.AppendGzipBytes(nil, []byte(strings.Repeat("x", 1000))))
			assert.NoError(t, err)

			return
		}
		writeTestString(t, w, strings.Repeat("x", 1000))
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{MaxResponseBodySizeValue: 100})
	defer client.CloseIdleConnections()
	for _, path := range []string{"/plain", "/gzip"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		require.NoError(t, err)
		resp, err := client.RoundTrip(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	}
}

func TestRoundTripCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/wait" {
			cancel()
			<-release

			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	defer close(release)
	client := newTestClient(t, &ConfigYaml{TimeoutValue: time.Second, MaxConnsPerHostValue: 1})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/wait", nil)
	require.NoError(t, err)
	err = roundTripError(client, req)
	require.ErrorIs(t, err, context.Canceled)
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	err = roundTripError(client, req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = writer.Write([]byte("late"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestRoundTripReplay(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			w.WriteHeader(http.StatusNoContent)

			return
		}
		calls.Add(1)
		if r.URL.Path == "/partial" {
			w.Header().Set("Content-Length", "99")
			writeTestString(t, w, "short")

			return
		}
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	cfg := newTestConfig(server.URL)
	cfg.RetryPolicyValue = newRetryPolicy(true)
	client := newTestClient(t, cfg)
	defer client.CloseIdleConnections()
	for _, testCase := range []struct {
		method, path, body string
		want               int32
	}{
		{http.MethodPost, "/", "data", 1},
		{http.MethodGet, "/", "data", 1},
		{http.MethodGet, "/partial", "", 1},
		{http.MethodGet, "/", "", 2},
		{http.MethodHead, "/", "", 2},
	} {
		_, err := client.Get(t.Context(), "/warm")
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), testCase.method, server.URL+testCase.path, strings.NewReader(testCase.body))
		require.NoError(t, err)
		if testCase.path == "/partial" {
			resp, readErr := client.RoundTrip(req)
			require.NoError(t, readErr)
			data, readErr := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.ErrorIs(t, readErr, io.ErrUnexpectedEOF)
			require.Equal(t, "short", string(data))
		} else {
			err = roundTripError(client, req)
			require.Error(t, err)
		}
		require.Equal(t, testCase.want, calls.Swap(0), "%s %s", testCase.method, testCase.path)
	}
}

func TestRoundTripInvalidRequest(t *testing.T) {
	t.Parallel()
	client := newTestClient(t, &ConfigYaml{})
	for _, target := range []string{"ftp://localhost/file", "/relative", "http://localhost/"} {
		body := &sdkBody{Reader: strings.NewReader("payload")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, body)
		require.NoError(t, err)
		if req.URL.Scheme == "http" {
			req.Header.Set("X-Test", "invalid\nvalue")
		}
		err = roundTripError(client, req)
		require.Error(t, err)
		require.EqualValues(t, 1, body.closes.Load())
	}
}

const requestTimeout = 5 * time.Second

//nolint:paralleltest // proxy selection uses process environment
func TestLoopbackBypassesProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("loopback request reached the proxy")
		w.WriteHeader(fasthttp.StatusForbidden)
	}))
	defer proxy.Close()

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(fasthttp.StatusOK)
	}))
	defer server.Close()

	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{BaseUrlValue: server.URL}, WithProxyFromEnvironment())
	require.NoError(t, err)
	defer client.CloseIdleConnections()
	_, err = client.Get(t.Context(), "/")
	require.NoError(t, err)
}

//nolint:paralleltest // proxy selection uses process environment
func TestCancelDuringProxyConnect(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		checkProxyCancellation(t, requestTimeout, context.Canceled)
	})
	t.Run("timeout", func(t *testing.T) {
		checkProxyCancellation(t, 500*time.Millisecond, context.DeadlineExceeded)
	})
}

func checkProxyCancellation(t *testing.T, timeout time.Duration, want error) {
	t.Helper()

	connected := make(chan struct{})
	release := make(chan struct{})

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, fasthttp.MethodConnect, r.Method)
		select {
		case <-connected:
			w.WriteHeader(http.StatusBadGateway)

			return
		default:
			close(connected)
		}
		<-release
		w.WriteHeader(fasthttp.StatusBadGateway)
	}))
	defer proxy.Close()
	defer close(release)

	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// proxy configuration is cached per destination in the shared pool
	_, port, err := net.SplitHostPort(proxy.Listener.Addr().String())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{TimeoutValue: timeout, MaxConnsPerHostValue: 1}, WithProxyFromEnvironment())
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://blocked-proxy.invalid:"+port+"/", nil)
	require.NoError(t, err)

	go func() {
		err := roundTripError(client, req)

		done <- err
	}()

	select {
	case <-connected:
		if errors.Is(want, context.Canceled) {
			cancel()
		}
	case <-time.After(requestTimeout):
		t.Fatal("proxy did not receive CONNECT")
	}

	select {
	case err := <-done:
		require.ErrorIs(t, err, want)
	case <-time.After(2 * time.Second):
		t.Fatal("request waited for the proxy response")
	}
	if errors.Is(want, context.Canceled) {
		next := req.WithContext(t.Context())
		require.ErrorIs(t, roundTripError(client, next), ErrNon200HttpCode)
	}
}

func roundTripError(client *ClientImpl, req *http.Request) error {
	resp, err := client.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}

	return err
}

func TestRoundTripWriteTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	timeout := 100 * time.Millisecond
	client := newTestClient(t, &ConfigYaml{WriteTimeoutValue: &timeout})
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), context.DeadlineExceeded)
	require.NoError(t, ctx.Err(), "write timeout must interrupt a blocked upload before the overall deadline")
}

//nolint:containedctx // the test context itself implements io.Closer
type closableContext struct {
	context.Context

	closed atomic.Bool
}

func (ctx *closableContext) Close() error {
	ctx.closed.Store(true)

	return nil
}

func TestRoundTripCallerContext(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{})
	defer client.CloseIdleConnections()
	ctx := &closableContext{Context: t.Context()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	require.NoError(t, roundTripError(client, req))
	require.False(t, ctx.closed.Load())
}

func TestRoundTripTLSHandshakeTimeout(t *testing.T) {
	t.Parallel()
	// the TCP handshake succeeds but the peer never replies to the TLS client hello
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	timeout := 100 * time.Millisecond
	client := newTestClient(t, &ConfigYaml{ReadTimeoutValue: &timeout})
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+listener.Addr().String(), nil)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), context.DeadlineExceeded)
	require.NoError(t, ctx.Err(), "a lazy TLS handshake must respect the read timeout")
}

type cancelAfterResponse struct{ cancel context.CancelFunc }

func (transport cancelAfterResponse) RoundTrip(_ *fasthttp.HostClient, _ *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	resp.Header.SetContentEncoding("gzip")
	resp.SetBody(fasthttp.AppendGzipBytes(nil, []byte("body")))
	transport.cancel()

	return false, nil
}

func TestRoundTripCanceledResponse(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newTestClient(t, &ConfigYaml{})
	client.client.Transport = cancelAfterResponse{cancel: cancel}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/", nil)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), context.Canceled)
}
