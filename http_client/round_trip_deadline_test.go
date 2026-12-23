package http_client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/pixality-inc/golang-core/logger"
)

func TestRoundTripNativeHandshake(t *testing.T) {
	t.Parallel()
	for _, stall := range []bool{false, true} {
		var attempts atomic.Int32
		server := httptest.NewUnstartedServer(http.NotFoundHandler())
		server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				attempts.Add(1)
			}
		}
		server.Config.ErrorLog = log.New(io.Discard, "", 0)
		release := make(chan struct{})
		if stall {
			server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(_ *tls.ClientHelloInfo) (*tls.Config, error) {
				<-release

				return nil, nil
			}}
		}
		server.StartTLS()
		timeout := requestTimeout
		if stall {
			timeout = 150 * time.Millisecond
		}
		client := newTestClient(t, &ConfigYaml{WriteTimeoutValue: &timeout, TimeoutValue: requestTimeout})
		_, err := client.Get(t.Context(), server.URL)
		close(release)
		server.Close()
		client.CloseIdleConnections()
		if stall {
			require.ErrorIs(t, err, fasthttp.ErrTLSHandshakeTimeout)
		} else {
			var verifyErr *tls.CertificateVerificationError
			require.ErrorAs(t, err, &verifyErr)
		}
		assert.EqualValues(t, 1, attempts.Load())
	}
}

//nolint:paralleltest // proxy selection uses process environment
func TestRoundTripNativeDialBudget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		time.Sleep(150 * time.Millisecond)
		if _, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		req, err := http.ReadRequest(buf.Reader)
		if err != nil {
			return
		}
		assert.NoError(t, req.Body.Close())
		writeTestString(t, conn, "HTTP/1.1 204 No Content\r\n\r\n")
	}))
	defer server.Close()
	t.Setenv("HTTP_PROXY", server.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("REQUEST_METHOD", "")
	for _, unused := range []bool{false, true} {
		writeTimeout := 75 * time.Millisecond
		client, err := NewClientImpl(logger.NewLoggableImplWithService("test"), &ConfigYaml{WriteTimeoutValue: &writeTimeout, TimeoutValue: requestTimeout}, WithProxyFromEnvironment())
		require.NoError(t, err)
		if unused {
			configure := client.client.ConfigureClient
			client.client.ConfigureClient = func(host *fasthttp.HostClient) error {
				if err := configure(host); err != nil {
					return err
				}
				slot, err := host.AcquireConn(10*time.Millisecond, false)
				if err != nil {
					return err
				}
				host.ReleaseConn(slot)

				return nil
			}
		}
		_, err = client.Post(t.Context(), "http://test.invalid/")
		client.CloseIdleConnections()
		assert.NoError(t, err, "unused slot %v", unused)
	}
}

func TestRoundTripIPv6(t *testing.T) {
	t.Parallel()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp6", "[::1]:0")
	if err != nil {
		t.Skip(err)
	}
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	require.NoError(t, roundTripError(client, req))
}

func TestRoundTripUploadHeaders(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	for _, expect := range []bool{false, true} {
		reader, writer := io.Pipe()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
		require.NoError(t, err)
		if expect {
			req.Header.Set("Expect", "100-continue")
		} else {
			req.ContentLength = 8192
		}
		resp, err := client.RoundTrip(req)
		require.NoError(t, writer.Close())
		if assert.NoError(t, err) {
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		}
	}
}

func TestRoundTripPartialResponseTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTestString(t, conn, "HTTP/1.1 429 Too Many Requests\r\nRetry-After: 30\r\nContent-Length: 15\r\n\r\nabc")
		// the connection ends when the client times out reading the body
		if _, err = io.Copy(io.Discard, conn); err != nil && !errors.Is(err, syscall.ECONNRESET) {
			assert.NoError(t, err)
		}
	}))
	defer server.Close()
	timeout := 100 * time.Millisecond
	client := newTestClient(t, &ConfigYaml{ReadTimeoutValue: &timeout, MaxConnsPerHostValue: 1})
	defer client.CloseIdleConnections()
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		var body io.Reader
		reader, writer := io.Pipe()
		if method == http.MethodPost {
			body = reader
			go func() {
				if _, err := io.WriteString(writer, "a"); err != nil {
					assert.ErrorIs(t, err, io.ErrClosedPipe)
				}
			}()
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL, body)
		require.NoError(t, err)
		resp, err := client.RoundTrip(req)
		ctxErr := ctx.Err()
		cancel()
		require.NoError(t, ctxErr)
		require.NoError(t, writer.Close())
		if !assert.NoError(t, err, method) {
			continue
		}
		assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
		assert.Equal(t, "30", resp.Header.Get("Retry-After"))
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, "abc", string(data))
		var timeoutErr net.Error
		require.ErrorAs(t, err, &timeoutErr)
		assert.True(t, timeoutErr.Timeout())
	}
}

func TestRoundTripUploadReadError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTestString(t, conn, "HTTP/1.1 xyz Bad\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: time.Second})
	defer client.CloseIdleConnections()
	reader, writer := io.Pipe()
	defer writer.Close()
	go func() {
		if _, err := io.Copy(writer, strings.NewReader("a")); err != nil {
			assert.ErrorIs(t, err, io.ErrClosedPipe)
		}
	}()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	require.ErrorContains(t, roundTripError(client, req), "invalid response status")
}

func TestRoundTripNativeStreamPool(t *testing.T) {
	t.Parallel()
	peers := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		if r.URL.Path == "/blocked" {
			w.Header().Set("Content-Length", "10")
			writeTestString(t, w, "x")
			assert.NoError(t, http.NewResponseController(w).Flush())
			select {
			case <-r.Context().Done():
			case <-time.After(requestTimeout):
				t.Error("idle stream still open")
			}

			return
		}
		writeTestString(t, w, "ok")
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 1})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	response, err := client.GetStream(t.Context(), server.URL)
	require.NoError(t, err)
	body := response.GetBody()
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, "ok", string(data))
	require.NoError(t, body.Close())
	require.NoError(t, roundTripError(client, req))
	firstPeer := <-peers
	require.Equal(t, firstPeer, <-peers)
	response, err = client.GetStream(t.Context(), server.URL+"/blocked")
	require.NoError(t, err)
	body = response.GetBody()
	_, err = io.ReadFull(body, make([]byte, 1))
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, readErr := body.Read(make([]byte, 1))
		done <- readErr
	}()
	require.NoError(t, body.Close())
	select {
	case readErr := <-done:
		require.Error(t, readErr)
	case <-time.After(requestTimeout):
		t.Fatal("read still blocked after close")
	}
	require.NoError(t, roundTripError(client, req))
	blockedPeer := <-peers
	require.NotEqual(t, blockedPeer, <-peers)
}
