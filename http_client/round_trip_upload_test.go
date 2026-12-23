package http_client

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestRoundTripSourceFailureDuringHeaders(t *testing.T) {
	t.Parallel()
	partial := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTestString(t, conn, "HTTP/1.1 ")
		close(partial)
		<-release
	}))
	defer server.Close()
	defer close(release)
	client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 1})
	defer client.CloseIdleConnections()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- roundTripError(client, req) }()
	select {
	case <-partial:
	case <-time.After(requestTimeout):
		t.Fatal("request headers missing")
	}
	time.Sleep(50 * time.Millisecond)
	cause := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	require.NoError(t, writer.CloseWithError(cause))
	select {
	case err = <-done:
		require.ErrorIs(t, err, cause)
	case <-time.After(time.Second):
		t.Fatal("source failure did not interrupt the partial response")
	}
}

func TestRoundTripFixedUploadBeforeEOF(t *testing.T) {
	t.Parallel()
	for _, secure := range []bool{false, true} {
		received := make(chan string, 1)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			received <- string(data)
			w.WriteHeader(http.StatusNoContent)
		}))
		if secure {
			server.StartTLS()
		} else {
			server.Start()
		}
		defer server.Close()
		client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout, InsecureSkipVerifyValue: secure})
		defer client.CloseIdleConnections()
		reader, writer := io.Pipe()
		defer writer.Close()
		const payload = "data"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
		require.NoError(t, err)
		req.ContentLength = int64(len(payload))
		done := make(chan error, 1)
		go func() { done <- roundTripError(client, req) }()
		_, err = io.WriteString(writer, payload)
		require.NoError(t, err)
		select {
		case data := <-received:
			require.Equal(t, payload, data)
		case <-time.After(time.Second):
			t.Fatal("payload still buffered while waiting for EOF")
		}
		require.NoError(t, writer.Close())
		require.NoError(t, <-done)
	}
}

func TestRoundTripTLSInterrupt(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{InsecureSkipVerifyValue: true})
	defer client.CloseIdleConnections()
	raw, peer := net.Pipe()
	defer peer.Close()
	client.client.Dial = func(_ string) (net.Conn, error) { return raw, nil }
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
	require.NoError(t, peer.SetReadDeadline(deadline))
	_, err = side.Read(make([]byte, 4096))
	require.NoError(t, err)
	// the peer does not read close_notify
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err = <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("TLS shutdown blocked cancellation")
	}
}

type brokenUploadConn struct {
	net.Conn

	sentHeaders bool
	failed      chan struct{}
}

func (c *brokenUploadConn) Write(data []byte) (int, error) {
	if c.sentHeaders {
		close(c.failed)

		return 0, &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}
	}
	c.sentHeaders = true

	return c.Conn.Write(data)
}

func TestRoundTripAfterWriteError(t *testing.T) {
	t.Parallel()
	for _, limits := range []struct {
		read     time.Duration
		deadline bool
	}{{read: time.Second}, {deadline: true}, {}} {
		synctest.Test(t, func(t *testing.T) {
			failed := make(chan struct{})
			raw, peer := net.Pipe()
			defer peer.Close()
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				if _, err := peer.Read(make([]byte, 4096)); !assert.NoError(t, err) {
					return
				}
				<-failed
				time.Sleep(20 * time.Millisecond)
				writeTestString(t, peer, "HTTP/1.1 413 Too Large\r\n")
				time.Sleep(150 * time.Millisecond)
				writeTestString(t, peer, "Content-Length: 5\r\n\r\na")
				time.Sleep(225 * time.Millisecond)
				writeTestString(t, peer, "bcde")
			}()
			defer func() { _ = raw.Close(); <-peerDone }()
			const payload = "data"
			body := &requestBody{Reader: strings.NewReader(payload), length: len(payload), close: http.NoBody.Close}
			var req fasthttp.Request
			req.SetRequestURI("http://upload.test/")
			req.Header.SetMethod(http.MethodPost)
			req.SetBodyStream(body, body.length)
			defer req.Reset()
			var resp fasthttp.Response
			defer resp.Reset()
			ctx := t.Context()
			if limits.deadline {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, requestTimeout)
				defer stop()
			}
			call := sdkRequest{ctx: ctx, uploadBody: body}
			conn := &brokenUploadConn{Conn: raw, failed: failed}
			_, err := call.sdkExchange(&fasthttp.HostClient{ReadTimeout: limits.read}, conn, &req, &resp)
			require.NoError(t, err)
			require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode())
			require.NoError(t, call.bodyErr)
			require.Equal(t, "abcde", string(resp.Body()))
		})
	}
}

func TestRoundTripPoolOrder(t *testing.T) {
	t.Parallel()
	busy := make(chan struct{})
	release := make(chan struct{})
	order := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/busy" {
			close(busy)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		} else {
			order <- r.URL.Path
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 1, MaxConnWaitTimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	done := make(chan error, 3)
	native := func(path string) {
		_, err := client.Get(ctx, server.URL+path)
		done <- err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/sdk", nil)
	require.NoError(t, err)
	go native("/busy")
	select {
	case <-busy:
	case <-ctx.Done():
		close(release)
		t.Fatal("first request did not start")
	}
	go func() { done <- roundTripError(client, req) }()
	time.Sleep(50 * time.Millisecond)
	go native("/native")
	time.Sleep(50 * time.Millisecond)
	close(release)
	for range 3 {
		require.NoError(t, <-done)
	}
	require.Len(t, order, 2)
	require.Equal(t, "/sdk", <-order)
}

func TestRoundTripStreamQueue(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeTestString(t, w, "data") }))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{MaxConnsPerHostValue: 1, MaxConnWaitTimeoutValue: 150 * time.Millisecond})
	defer client.CloseIdleConnections()
	stream, err := client.GetStream(t.Context(), server.URL)
	require.NoError(t, err)
	body := stream.GetBody()
	defer body.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, roundTripError(client, req.WithContext(ctx)), context.DeadlineExceeded)
	require.ErrorIs(t, roundTripError(client, req), fasthttp.ErrNoFreeConns)
	_, err = io.Copy(io.Discard, body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.NoError(t, roundTripError(client, req))
}
