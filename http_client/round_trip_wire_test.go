package http_client

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoundTripWireBody(t *testing.T) {
	t.Parallel()
	for _, secure := range []bool{false, true} {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			_, err = w.Write(data)
			assert.NoError(t, err)
		}))
		if secure {
			server.StartTLS()
		} else {
			server.Start()
		}
		defer server.Close()
		client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout, InsecureSkipVerifyValue: secure})
		defer client.CloseIdleConnections()
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
			for _, payload := range []string{"abc", `{"content":"hello"}`, strings.Repeat("1234567890", 16384)} {
				req, err := http.NewRequestWithContext(t.Context(), method, server.URL+"/messages", bytes.NewBufferString(payload))
				require.NoError(t, err)
				resp, err := client.RoundTrip(req)
				require.NoError(t, err)
				data, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				assert.Equalf(t, payload, string(data), "tls=%t method=%s size=%d prefix=%q", secure, method, len(payload), data[:min(len(data), 24)])
			}
		}
	}
}

func TestRoundTripExpectRejection(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
		defer cancel()
		deadline, _ := ctx.Deadline()
		assert.NoError(t, conn.SetReadDeadline(deadline))
		_, err = buf.Peek(1)
		assert.Error(t, err, "body sent before permission")
		writeTestString(t, conn, "HTTP/1.1 417 Expectation Failed\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader("data"))
	require.NoError(t, err)
	req.Header.Set("Expect", "100-continue")
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusExpectationFailed, resp.StatusCode)
}

func TestRoundTripInterimDuringUpload(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"100 Continue", "103 Early Hints"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			reader, writer := io.Pipe()
			defer writer.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, buf, err := http.NewResponseController(w).Hijack()
				if !assert.NoError(t, err) {
					return
				}
				defer conn.Close()
				writeTestString(t, conn, "HTTP/1.1 "+status+"\r\n\r\n")
				time.Sleep(250 * time.Millisecond)
				if _, err = io.WriteString(writer, "data"); err != nil {
					return
				}
				_ = writer.Close()
				data := make([]byte, 4)
				if _, err = io.ReadFull(buf.Reader, data); !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "data", string(data))
				writeTestString(t, conn, "HTTP/1.1 201 Created\r\nContent-Length: 0\r\n\r\n")
			}))
			defer server.Close()
			readTimeout, writeTimeout := 100*time.Millisecond, 800*time.Millisecond
			client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout, ReadTimeoutValue: &readTimeout, WriteTimeoutValue: &writeTimeout})
			defer client.CloseIdleConnections()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
			require.NoError(t, err)
			req.ContentLength = 4
			if status == "100 Continue" {
				req.Header.Set("Expect", "100-continue")
			}
			resp, err := client.RoundTrip(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusCreated, resp.StatusCode)
		})
	}
}

func TestRoundTripEarlyResponseBody(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTestString(t, conn, "HTTP/1.1 413 Too Large\r\nContent-Length: 5\r\n\r\na")
		time.Sleep(250 * time.Millisecond)
		writeTestString(t, conn, "bcde")
	}))
	defer server.Close()
	readTimeout, writeTimeout := time.Second, 100*time.Millisecond
	client := newTestClient(t, &ConfigYaml{TimeoutValue: requestTimeout, ReadTimeoutValue: &readTimeout, WriteTimeoutValue: &writeTimeout})
	defer client.CloseIdleConnections()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	req.ContentLength = 4
	resp, err := client.RoundTrip(req)
	require.NoError(t, err)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	require.NoError(t, err)
	require.Equal(t, "abcde", string(data))
}

func TestRoundTripContextBeforeReadTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/partial" {
			w.Header().Set("Content-Length", "10")
			if _, err := io.WriteString(w, "abc"); err != nil {
				return
			}
			_ = http.NewResponseController(w).Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	timeout := time.Second
	client := newTestClient(t, &ConfigYaml{ReadTimeoutValue: &timeout})
	defer client.CloseIdleConnections()
	for _, path := range []string{"/", "/partial"} {
		for range 24 {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
			require.NoError(t, err)
			err = roundTripError(client, req)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
	}
}

func TestRoundTripNativeConnect(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"", "Content-Length: 0\r\n"} {
		closed := make(chan error, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				w.WriteHeader(http.StatusNoContent)

				return
			}
			conn, buf, err := http.NewResponseController(w).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			defer conn.Close()
			writeTestString(t, conn, "HTTP/1.1 200 Connection Established\r\n"+header+"\r\n")
			_, err = buf.ReadByte()
			closed <- err
		}))
		defer server.Close()
		client := newTestClient(t, &ConfigYaml{TimeoutValue: 500 * time.Millisecond, MaxConnsPerHostValue: 1})
		defer client.CloseIdleConnections()
		resp, err := client.Do(t.Context(), http.MethodConnect, server.URL)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.GetStatusCode())
		require.Empty(t, resp.GetBody())
		_, err = client.Get(t.Context(), server.URL+"/next")
		require.NoError(t, err)
		select {
		case err = <-closed:
			require.ErrorIs(t, err, io.EOF)
		case <-time.After(requestTimeout):
			t.Fatal("tunnel still open")
		}
	}
}

func TestRoundTripNativeRedirectTimeout(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		if r.URL.Path == "/go" {
			http.Redirect(w, r, "/end", http.StatusFound)

			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newTestClient(t, &ConfigYaml{TimeoutValue: 400 * time.Millisecond, FollowRedirectsValue: true})
	defer client.CloseIdleConnections()
	resp, err := client.Get(t.Context(), server.URL+"/go")
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, resp.GetStatusCode())
}
