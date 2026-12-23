package http_client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type slowUploadClose struct{ io.Reader }

func (slowUploadClose) Close() error {
	time.Sleep(100 * time.Millisecond)

	return nil
}

var errSourceChecksum = errors.New("source checksum failure")

type failedUploadSource struct{ err error }

func (source failedUploadSource) Read(buf []byte) (int, error) {
	return copy(buf, "data"), source.err
}

func TestRoundTripUploadFailureBeforeSuccess(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "data", string(data))
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	for _, source := range []io.Reader{failedUploadSource{errSourceChecksum}, strings.NewReader("dataEXCESS")} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL, slowUploadClose{source})
		require.NoError(t, err)
		req.ContentLength = 4
		err = roundTripError(client, req)
		if _, ok := source.(failedUploadSource); ok {
			assert.ErrorIs(t, err, errSourceChecksum)
		} else {
			assert.ErrorContains(t, err, "longer than the declared content length")
		}
	}
}

func TestRoundTripDeadlineAfterPayload(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "data", string(data))
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	for _, expectTimeout := range []bool{true, false} {
		read, write := 100*time.Millisecond, time.Second
		if !expectTimeout {
			read, write = write, read
		}
		client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout, ReadTimeoutValue: &read, WriteTimeoutValue: &write})
		defer client.CloseIdleConnections()
		reader, writer := io.Pipe()
		defer writer.Close()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL, reader)
		require.NoError(t, err)
		req.ContentLength = 4
		go func() { _, err := io.WriteString(writer, "data"); assert.NoError(t, err) }()
		err = roundTripError(client, req)
		if expectTimeout {
			var opErr *net.OpError
			if assert.ErrorAs(t, err, &opErr) {
				assert.Equal(t, "read", opErr.Op)
				assert.True(t, opErr.Timeout())
			}
		} else {
			assert.NoError(t, err)
		}
	}
}

type tlsCloseSignal struct {
	net.Conn

	closing chan struct{}
}

func (c *tlsCloseSignal) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && time.Until(deadline) > 0 {
		select {
		case c.closing <- struct{}{}:
		default:
		}
	}

	return c.Conn.SetWriteDeadline(deadline)
}

func TestRoundTripCancelTLSClose(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{InsecureSkipVerifyValue: true})
	defer client.CloseIdleConnections()
	raw, peer := net.Pipe()
	defer peer.Close()
	closing := make(chan struct{}, 1)
	client.client.Dial = func(_ string) (net.Conn, error) { return &tlsCloseSignal{Conn: raw, closing: closing}, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- roundTripError(client, req) }()
	side := tls.Server(peer, server.TLS)
	deadlineCtx, stop := context.WithTimeout(t.Context(), requestTimeout)
	defer stop()
	deadline, _ := deadlineCtx.Deadline()
	require.NoError(t, peer.SetDeadline(deadline))
	_, err = side.Read(make([]byte, 4096))
	require.NoError(t, err)
	writeTestString(t, side, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
	select {
	case <-closing:
	case <-time.After(requestTimeout):
		t.Fatal("missing TLS close notification")
	}
	cancel()
	select {
	case err = <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt TLS shutdown")
	}
}

type delayedPoolClose struct {
	net.Conn

	closing chan struct{}
	release chan struct{}
}

func (c *delayedPoolClose) Close() error {
	close(c.closing)
	<-c.release

	return c.Conn.Close()
}

func TestRoundTripWaitForPoolCleanup(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"native", "sdk", "canceled", "new host"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeTestString(t, w, "hello") }))
			defer server.Close()
			client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 2, MaxConnWaitTimeoutValue: time.Second})
			var count atomic.Int32
			closing, release := make(chan struct{}), make(chan struct{})
			defer client.CloseIdleConnections()
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			client.client.Dial = func(addr string) (net.Conn, error) {
				conn, err := fasthttp.Dial(addr)
				if err == nil && count.Add(1) == 1 {
					return &delayedPoolClose{Conn: conn, closing: closing, release: release}, nil
				}

				return conn, err
			}
			open := func() io.ReadCloser {
				resp, err := client.GetStream(t.Context(), server.URL)
				require.NoError(t, err)

				return resp.GetBody()
			}
			for _, body := range []io.ReadCloser{open(), open()} {
				_, err := io.Copy(io.Discard, body)
				require.NoError(t, err)
				require.NoError(t, body.Close())
			}
			require.Equal(t, 2, client.client.IdleConnsCount())
			go client.CloseIdleConnections()
			select {
			case <-closing:
			case <-time.After(requestTimeout):
				t.Fatal("cleanup did not start")
			}
			if kind == "new host" {
				other := httptest.NewServer(http.NotFoundHandler())
				defer other.Close()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, other.URL, nil)
				require.NoError(t, err)
				done := make(chan error, 1)
				go func() { done <- roundTripError(client, req) }()
				select {
				case err = <-done:
					require.NoError(t, err)
				case <-time.After(time.Second):
					unblock()
					require.NoError(t, <-done)
					t.Fatal("idle shutdown blocked another host")
				}

				return
			}
			third := open()
			defer third.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			require.NoError(t, err)
			timer := time.AfterFunc(50*time.Millisecond, func() {
				if kind == "canceled" {
					cancel()

					return
				}
				unblock()
			})
			defer timer.Stop()
			if kind == "native" {
				_, err = client.Get(ctx, server.URL)
			} else {
				err = roundTripError(client, req)
			}
			if kind == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type signaledBody struct {
	io.Reader

	closed chan struct{}
}

func (b signaledBody) Close() error {
	close(b.closed)

	return nil
}

type heldPayloadWrite struct {
	net.Conn

	closed <-chan struct{}
}

func (c heldPayloadWrite) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if string(data) == "data" && err == nil {
		<-c.closed
	}

	return n, err
}

func TestRoundTripExcessAfterReply(t *testing.T) {
	t.Parallel()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	raw, peer := net.Pipe()
	defer peer.Close()
	body := signaledBody{Reader: strings.NewReader("dataEXCESS"), closed: make(chan struct{})}
	client.client.Dial = func(_ string) (net.Conn, error) { return heldPayloadWrite{Conn: raw, closed: body.closed}, nil }
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://upload.test/", body)
	require.NoError(t, err)
	req.ContentLength = 4
	done := make(chan error, 1)
	go func() { done <- roundTripError(client, req) }()
	_, err = peer.Read(make([]byte, 4096))
	require.NoError(t, err)
	data := make([]byte, 4)
	_, err = io.ReadFull(peer, data)
	require.NoError(t, err)
	require.Equal(t, "data", string(data))
	writeTestString(t, peer, "HTTP/1.1 201 Created\r\nContent-Length: 0\r\n\r\n")
	require.ErrorContains(t, <-done, "longer than the declared content length")
}

func TestRoundTripMissingBody(t *testing.T) {
	t.Parallel()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	client.client.Dial = func(_ string) (net.Conn, error) {
		t.Error("unexpected dial")

		return nil, net.ErrClosed
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://upload.test/", nil)
	require.NoError(t, err)
	req.ContentLength = 4
	require.ErrorIs(t, roundTripError(client, req), errInvalidRequest)
}

func TestRoundTripTLSBodyTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	readTimeout, writeTimeout := 100*time.Millisecond, time.Second
	client := newTestClient(t, &ConfigYaml{
		InsecureSkipVerifyValue: true,
		ReadTimeoutValue:        &readTimeout,
		WriteTimeoutValue:       &writeTimeout,
		TimeoutValue:            2 * time.Second,
	})
	defer client.CloseIdleConnections()
	raw, peer := net.Pipe()
	defer peer.Close()
	client.client.Dial = func(_ string) (net.Conn, error) { return raw, nil }
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		side := tls.Server(peer, server.TLS)
		if _, readErr := side.Read(make([]byte, 4096)); assert.NoError(t, readErr) {
			writeTestString(t, side, "HTTP/1.1 503 Busy\r\nContent-Length: 8\r\n\r\nbody")
		}
	}()
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	<-done
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	data, err := io.ReadAll(resp.Body)
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())
	require.Equal(t, "body", string(data))
}
