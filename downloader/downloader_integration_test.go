package downloader_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/pixality-inc/golang-core/downloader"
	"github.com/pixality-inc/golang-core/http_client"
	"github.com/pixality-inc/golang-core/retry"
)

func TestDownloader_DownloadStreamRetry(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)

				return
			}
			if err := conn.Close(); err != nil {
				t.Error(err)
			}

			return
		}
		if _, err := io.WriteString(w, "file"); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	client, err := downloader.NewDownloader(&http_client.ConfigYaml{
		RetryPolicyValue: &retry.ConfigYaml{EnabledValue: true, MaxAttemptsValue: 2},
	})
	require.NoError(t, err)
	reader, err := client.DownloadStream(t.Context(), server.URL)
	require.NoError(t, err)
	defer reader.Close()
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "file", string(body))
	require.EqualValues(t, 2, calls.Load())
}

func TestDownloader_Download_Integration(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)

		_, err := w.Write([]byte("hello"))
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	for _, stream := range []bool{false, true} {
		cfg := &http_client.ConfigYaml{TimeoutValue: 5 * time.Second, StreamResponseBodyValue: stream}
		client, err := downloader.NewDownloader(cfg)
		require.NoError(t, err)
		body, err := client.Download(t.Context(), server.URL)
		require.NoError(t, err)
		require.Equal(t, "hello", string(body))

		cfg.MaxResponseBodySizeValue = 2
		limited, err := downloader.NewDownloader(cfg)
		require.NoError(t, err)
		_, err = limited.Download(t.Context(), server.URL)
		require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)

		reader, err := limited.DownloadStream(t.Context(), server.URL)
		require.NoError(t, err)
		data, err := io.ReadAll(reader)
		require.NoError(t, reader.Close())
		require.NoError(t, err)
		require.Equal(t, "hello", string(data))
	}
}
