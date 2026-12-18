package http_client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/pixality-inc/golang-core/logger"
	"github.com/pixality-inc/golang-core/retry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestClientImpl_GetStream_Success(t *testing.T) {
	t.Parallel()

	expectedBody := "streaming response body content"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/stream", r.URL.Path)

		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)

		if _, err := w.Write([]byte(expectedBody)); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	log := logger.NewLoggableImplWithService("test")
	client, err := NewClientImpl(log, config)
	require.NoError(t, err)

	resp, err := client.GetStream(context.Background(), "/stream")
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, http.StatusOK, resp.GetStatusCode())

	stream := resp.GetBody()
	defer stream.Close()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Equal(t, expectedBody, string(body))
}

func TestClientImpl_GetStream_NoContent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newTestClient(t, newTestConfig(server.URL))
	response, err := client.GetStream(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, response.GetStatusCode())
	body := response.GetBody()
	defer body.Close()
	n, err := body.Read(make([]byte, 1))
	assert.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
}

func TestClientImpl_GetStream_LimitsOnlyBufferedErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error" {
			w.WriteHeader(http.StatusBadRequest)
		}
		assert.NoError(t, http.NewResponseController(w).Flush())
		writeTestString(t, w, "123456")
	}))
	defer server.Close()

	client := newTestClient(t, &ConfigYaml{BaseUrlValue: server.URL, MaxResponseBodySizeValue: 5})
	response, err := client.GetStream(t.Context(), "/")
	require.NoError(t, err)
	defer response.GetBody().Close()
	data, err := io.ReadAll(response.GetBody())
	require.NoError(t, err)
	assert.Equal(t, "123456", string(data))

	response, err = client.GetStream(t.Context(), "/error")
	assert.Nil(t, response)
	require.ErrorIs(t, err, ErrBadRequest)
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
}

func TestClientImpl_GetStream_NotFound(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)

		if _, err := w.Write([]byte("not found")); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	log := logger.NewLoggableImplWithService("test")
	client, err := NewClientImpl(log, config)
	require.NoError(t, err)

	resp, err := client.GetStream(context.Background(), "/missing")
	require.ErrorIs(t, err, ErrNotFound)
	require.Nil(t, resp)
}

func TestClientImpl_GetStream_BadRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)

		if _, err := w.Write([]byte("bad request")); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	log := logger.NewLoggableImplWithService("test")
	client, err := NewClientImpl(log, config)
	require.NoError(t, err)

	resp, err := client.GetStream(context.Background(), "/bad")
	require.ErrorIs(t, err, ErrBadRequest)
	require.Nil(t, resp)
}

func TestClientImpl_GetStream_ServerError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)

		if _, err := w.Write([]byte("server error")); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	log := logger.NewLoggableImplWithService("test")
	client, err := NewClientImpl(log, config)
	require.NoError(t, err)

	resp, err := client.GetStream(context.Background(), "/error")
	require.ErrorIs(t, err, ErrNon200HttpCode)
	require.Nil(t, resp)
}

func TestClientImpl_GetStream_ContextCanceled(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	log := logger.NewLoggableImplWithService("test")
	client, err := NewClientImpl(log, config)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resp, err := client.GetStream(ctx, "/test")
	require.Error(t, err)
	require.Nil(t, resp)
}

func TestClientImpl_GetStream_BodyCloseDoesNotPanic(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)

		if _, err := w.Write([]byte("data")); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	log := logger.NewLoggableImplWithService("test")
	client, err := NewClientImpl(log, config)
	require.NoError(t, err)

	resp, err := client.GetStream(context.Background(), "/test")
	require.NoError(t, err)

	// Read and close — should not panic
	_, err = io.ReadAll(resp.GetBody())
	require.NoError(t, err)

	require.NotPanics(t, func() {
		_ = resp.GetBody().Close()
	})
}

func TestClientImpl_GetStreamRetryTruncatedHeaders(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name        string
		enabled     bool
		maxAttempts int
		failures    int32
		wantCalls   int32
	}{
		{"recover", true, 2, 1, 2},
		{"exhausted", true, 2, 2, 2},
		{"single_attempt", true, 1, 1, 1},
		{"disabled_uses_fasthttp", false, 2, 1, 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/file?part=1", r.RequestURI)
				if calls.Add(1) <= testCase.failures {
					conn, _, err := http.NewResponseController(w).Hijack()
					if !assert.NoError(t, err) {
						return
					}
					defer conn.Close()
					writeTestString(t, conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n")

					return
				}
				writeTestString(t, w, "ok")
			}))
			defer server.Close()

			policy := &retry.ConfigYaml{EnabledValue: testCase.enabled, MaxAttemptsValue: testCase.maxAttempts}
			client := newTestClient(t, &ConfigYaml{BaseUrlValue: server.URL, RetryPolicyValue: policy})
			// A later edit to the source config must not change this client's attempt limit.
			policy.MaxAttemptsValue = 1
			resp, err := client.GetStream(t.Context(), "/file", WithQueryParam("part", "1"))
			assert.Equal(t, testCase.wantCalls, calls.Load())
			if testCase.failures >= testCase.wantCalls {
				require.ErrorIs(t, err, io.EOF)
				require.Nil(t, resp)

				return
			}
			require.NoError(t, err)
			defer resp.GetBody().Close()
			body, err := io.ReadAll(resp.GetBody())
			require.NoError(t, err)
			assert.Equal(t, "ok", string(body))
		})
	}
}

func TestClientImpl_GetStreamNoReplayAfterHeaders(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "10")
		writeTestString(t, w, "abc")
	}))
	defer server.Close()

	for _, cfg := range []*ConfigYaml{
		{},
		{StreamResponseBodyValue: true},
		{RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2}},
	} {
		cfg.BaseUrlValue = server.URL
		client := newTestClient(t, cfg)
		calls.Store(0)
		resp, err := client.GetStream(t.Context(), "/")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.GetBody())
		require.NoError(t, resp.GetBody().Close())
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.Equal(t, "abc", string(body))
		assert.EqualValues(t, 1, calls.Load())
	}
}

func TestClientImpl_GetStreamTruncatedErrorResponse(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusBadRequest)
		writeTestString(t, w, "abc")
	}))
	defer server.Close()

	config := newTestConfig(server.URL)
	config.RetryPolicyValue = newRetryPolicy(false)
	client := newTestClient(t, config)
	response, err := client.GetStream(t.Context(), "/")
	require.Nil(t, response)
	require.ErrorIs(t, err, ErrBadRequest)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.EqualValues(t, 1, calls.Load())
}
