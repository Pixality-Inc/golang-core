package http_client

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/pixality-inc/golang-core/logger"
)

//nolint:paralleltest // process allocation counters must be sampled in isolation
func TestRoundTripTruncatedBodyAllocation(t *testing.T) {
	const advertisedSize = 8 << 20
	const budget = advertisedSize / 2
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(advertisedSize))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(budget))
}

func TestRoundTripInvalidGzip(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/done" {
			w.WriteHeader(http.StatusNoContent)

			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "/done")
			w.WriteHeader(http.StatusFound)
		} else {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		}
		writeTestString(t, w, "bad gzip")
	}))
	defer server.Close()
	client := &http.Client{Transport: newTestClient(t, &ConfigYaml{})}
	defer client.CloseIdleConnections()
	for _, path := range []string{"/limited", "/redirect"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		if path == "/redirect" {
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		} else {
			require.Error(t, err)
			require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
			require.Equal(t, "30", resp.Header.Get("Retry-After"))
			require.True(t, resp.Uncompressed)
		}
	}
}

func TestRoundTripExplicitUserAgent(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, present := r.Header["User-Agent"]
		if r.URL.Path == "/empty" {
			assert.False(t, present)
		} else {
			assert.Equal(t, "sdk", r.UserAgent())
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{NameValue: "native"})
	defer client.CloseIdleConnections()
	for path, value := range map[string]string{"/empty": "", "/custom": "sdk"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("User-Agent", value)
		require.NoError(t, roundTripError(client, req))
	}
}

func TestRoundTripCanceledWaiters(t *testing.T) {
	t.Parallel()
	var connections atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/busy":
			close(started)
			<-release
		case "/canceled":
			t.Error("canceled request reached the server")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 1, MaxConnWaitTimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	done := make(chan error, 1)
	go func() {
		_, err := client.Get(t.Context(), server.URL+"/busy")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(requestTimeout):
		t.Fatal("first request did not start")
	}
	for range 4 {
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/canceled", nil)
		require.NoError(t, err)
		timer := time.AfterFunc(25*time.Millisecond, cancel)
		err = roundTripError(client, req)
		timer.Stop()
		cancel()
		require.ErrorIs(t, err, context.Canceled)
	}
	close(release)
	require.NoError(t, <-done)
	_, err := client.Get(t.Context(), server.URL+"/next")
	require.NoError(t, err)
	require.EqualValues(t, 1, connections.Load())
}

//nolint:paralleltest // proxy selection uses process environment
func TestRoundTripProxyBudget(t *testing.T) {
	const timeout = 100 * time.Millisecond
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodConnect, r.Method)
		assert.Equal(t, "Basic dTpw", r.Header.Get("Proxy-Authorization"))
		select {
		case <-r.Context().Done():
		case <-time.After(8 * timeout):
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer proxyServer.Close()
	t.Setenv("HTTPS_PROXY", strings.Replace(proxyServer.URL, "://", "://u:p@", 1))
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{TimeoutValue: timeout, MaxConnsPerHostValue: 1}, WithProxyFromEnvironment())
	require.NoError(t, err)
	defer client.CloseIdleConnections()
	const target = "https://blocked.invalid/"
	ctx, cancel := context.WithTimeout(t.Context(), 4*timeout)
	defer cancel()
	_, err = client.Get(ctx, target)
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "proxy dial exceeded the request timeout")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), context.DeadlineExceeded)
	// the next call must get the slot immediately
	require.ErrorIs(t, roundTripError(client, req), context.DeadlineExceeded)
}

//nolint:paralleltest // proxy selection uses process environment
func TestRoundTripProxyTunnel(t *testing.T) {
	const target = "example.invalid:8080"
	var tunnels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodConnect, r.Method)
		assert.Equal(t, target, r.Host)
		tunnels.Add(1)
		assert.Equal(t, target, r.RequestURI)
		assert.Equal(t, "Basic dTpw", r.Header.Get("Proxy-Authorization"))
		conn, buffer, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		deadline, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		until, _ := deadline.Deadline()
		if !assert.NoError(t, conn.SetDeadline(until)) {
			return
		}
		writeTestString(t, conn, "HTTP/1.1 200 Connection Established\r\nX-Info: "+strings.Repeat("x", 5<<10)+"\r\n\r\n")
		for range 2 {
			inside, err := http.ReadRequest(buffer.Reader)
			if !assert.NoError(t, err) {
				return
			}
			assert.Empty(t, inside.Header.Get("Proxy-Authorization"))
			assert.Equal(t, "/inside", inside.RequestURI)
			assert.NoError(t, inside.Body.Close())
			writeTestString(t, conn, "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\ninside")
		}
	}))
	defer server.Close()
	t.Setenv("HTTP_PROXY", strings.Replace(server.URL, "://", "://u:p@", 1))
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("REQUEST_METHOD", "")
	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{TimeoutValue: requestTimeout, ReadBufferSizeValue: 16 << 10}, WithProxyFromEnvironment())
	require.NoError(t, err)
	defer client.CloseIdleConnections()
	const address = "http://" + target + "/inside"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
	require.NoError(t, err)
	require.NoError(t, roundTripError(client, req))
	resp, err := client.Get(t.Context(), address)
	require.NoError(t, err)
	require.Equal(t, "inside", string(resp.GetBody()))
	require.EqualValues(t, 1, tunnels.Load())
}

func TestRoundTripResponseBodyError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/limited":
			w.Header().Set("Retry-After", "30")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusTooManyRequests)
			writeTestString(t, w, "oops")
		case "/redirect":
			w.Header().Set("Location", "/done")
			w.WriteHeader(http.StatusFound)
			writeTestString(t, w, strings.Repeat("x", 1000))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: newTestClient(t, &ConfigYaml{MaxResponseBodySizeValue: 100, MaxConnsPerHostValue: 1})}
	defer client.CloseIdleConnections()
	for _, path := range []string{"/limited", "/redirect"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		if path == "/limited" {
			require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
			require.Equal(t, "30", resp.Header.Get("Retry-After"))
			require.EqualValues(t, 10, resp.ContentLength)
			require.Equal(t, "oops", string(data))
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		} else {
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		}
	}
}

func TestRoundTripEarlyResponse(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTestString(t, conn, "HTTP/1.1 413 Content Too Large\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: time.Second})
	defer client.CloseIdleConnections()
	reader, writer := io.Pipe()
	defer writer.Close()
	sent := make(chan error, 1)
	go func() {
		_, writeErr := io.WriteString(writer, strings.Repeat("x", 64<<10))
		sent <- writeErr
	}()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	if writeErr := <-sent; writeErr != nil {
		require.ErrorIs(t, writeErr, io.ErrClosedPipe)
	}
	_, err = writer.Write([]byte("late"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestRoundTripFreshConnectionAfterCancel(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 1, MaxConnWaitTimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var dials atomic.Int32
	client.client.DialTimeout = func(addr string, timeout time.Duration) (net.Conn, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(t.Context(), "tcp", addr)
		if dials.Add(1) == 1 {
			cancel()
		}

		return conn, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), context.Canceled)
	require.Error(t, roundTripError(client, req.WithContext(t.Context())))
	require.EqualValues(t, 1, calls.Load())
}

//nolint:paralleltest // proxy selection uses process environment
func TestRoundTripLongProxyBudget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(fasthttp.DefaultDialTimeout + 100*time.Millisecond):
			w.WriteHeader(http.StatusBadGateway)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	t.Setenv("HTTPS_PROXY", server.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{TimeoutValue: requestTimeout}, WithProxyFromEnvironment())
	require.NoError(t, err)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://long.invalid/", nil)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), ErrNon200HttpCode)
}

//nolint:paralleltest // proxy selection uses process environment
func TestRoundTripProxyFailureAttempts(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	t.Setenv("HTTPS_PROXY", server.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{}, WithProxyFromEnvironment())
	require.NoError(t, err)
	defer client.CloseIdleConnections()
	const target = "https://blocked.invalid/"
	_, err = client.Get(t.Context(), target)
	require.ErrorIs(t, err, ErrNon200HttpCode)
	require.EqualValues(t, 1, attempts.Swap(0))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	require.NoError(t, err)
	require.ErrorIs(t, roundTripError(client, req), ErrNon200HttpCode)
	require.EqualValues(t, 1, attempts.Load())
}

func TestRoundTripTLSWriteTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	timeout := requestTimeout
	client := newTestClient(t, &ConfigYaml{WriteTimeoutValue: &timeout, InsecureSkipVerifyValue: true})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.NotNil(t, resp.TLS)
	require.True(t, resp.TLS.HandshakeComplete)
	client.CloseIdleConnections()
	_, err = client.Get(t.Context(), server.URL)
	require.NoError(t, err)
}

func TestRoundTripUnusedPoolSlot(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	host := &fasthttp.HostClient{Addr: server.Listener.Addr().String(), MaxConns: 1}
	require.NoError(t, configureDial(host, false))
	defer host.CloseIdleConnections()
	// a timed out waiter can give an unused slot back to fasthttp
	unused, err := host.AcquireConn(0, false)
	require.NoError(t, err)
	host.ReleaseConn(unused)
	var req fasthttp.Request
	req.SetRequestURI(server.URL)
	req.Header.SetMethod(http.MethodGet)
	var resp fasthttp.Response
	call := sdkRequest{ctx: t.Context()}
	require.Error(t, call.roundTrip(host, &req, &resp))
	require.EqualValues(t, 1, calls.Load())
}
